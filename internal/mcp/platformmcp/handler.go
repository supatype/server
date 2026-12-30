// Package platformmcp is the platform MCP: account tools for the people who use Supatype itself, served
// at mcp.supatype.com. Like the project MCP it is a pure OAuth resource server. It holds no JWT secret
// and no database: it checks a token's claims without its signature, for a fast and correct 401, and
// sends the token to the control plane, which checks the signature, the live session and the person's
// organisations on every call.
package platformmcp

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/utilities"
)

// ResourceName is the name the metadata gives the resource.
const ResourceName = "Supatype"

// Deps is everything the platform MCP is built from.
type Deps struct {
	// Resource is the MCP's URL, the audience of its tokens (https://mcp.supatype.com/mcp).
	Resource string
	// Issuer is the issuer of its tokens, and the authorization server the metadata names.
	Issuer string
	// ControlPlaneURL is the control plane's internal base URL.
	ControlPlaneURL string
	// ProofKey is the key every control plane call is proved with, base64url.
	ProofKey string
	Audit    mcpserver.Auditor
	// MaxCallsPerAccount caps one account's tool calls in flight. Below 1 means no cap.
	MaxCallsPerAccount int
	// Builder includes the app builder's tools, instructions and resources. Off, no client is shown them.
	Builder bool
	// MaxCallsPerProject caps one project's data tool calls in flight, across every account. Below 1
	// means no cap.
	MaxCallsPerProject int
	// Usage counts data calls per verified project, on the platform surface. Nil counts nothing.
	Usage mcpserver.SurfaceCounter
	// HTTP is the client for control plane calls. Nil uses one with a timeout and no redirects.
	HTTP  *http.Client
	Clock func() time.Time
}

// Handler assembles the service: /health, the metadata, and the Streamable HTTP endpoint behind the
// claims pre-check. Only the Authorization header is read; cookies are ignored.
func Handler(d Deps) (http.Handler, error) {
	if d.Audit == nil || d.Resource == "" || d.Issuer == "" || d.ControlPlaneURL == "" || d.ProofKey == "" {
		return nil, errors.New("platformmcp: Resource, Issuer, ControlPlaneURL, ProofKey and Audit are required")
	}
	if d.Clock == nil {
		d.Clock = time.Now
	}
	if d.HTTP == nil {
		d.HTTP = defaultClient()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	meta := auth.ProtectedResourceMetadataHandler(metadataOf(d))
	mux.Handle(mcpserver.MetadataPath, meta)
	mux.Handle(mcpserver.MetadataPath+mcpserver.MCPPath, meta)
	mux.Handle(mcpserver.MCPPath, endpoint(d))
	return mux, nil
}

func metadataOf(d Deps) *oauthex.ProtectedResourceMetadata {
	return &oauthex.ProtectedResourceMetadata{
		Resource:               d.Resource,
		AuthorizationServers:   []string{d.Issuer},
		ScopesSupported:        Scopes(),
		BearerMethodsSupported: []string{"header"},
		ResourceName:           ResourceName,
	}
}

// endpoint is the protected endpoint. Stateless: every request is pre-checked and gets its own
// session, so none outlives the token that opened it. The server and its tools are built once and
// hold nothing of a request: each call reads its caller from the request it arrived on. Two servers
// are built (read, read and write records, and those with the schema and code tools), and a request is
// given the one its token's scope allows. A token that may deploy, and that the control plane has accepted, is also
// given the larger request limit those tools need; every other token keeps the SDK's.
func endpoint(d Deps) http.Handler {
	cp := controlPlane{base: strings.TrimRight(d.ControlPlaneURL, "/"), key: d.ProofKey, http: d.HTTP, clock: d.Clock, confirmed: newConfirmedTokens(d.Clock)}
	e := tools{cp: cp, groups: deployGroups(d.Builder), frame: mcpserver.Frame[string]{
		Audit: d.Audit, Clock: d.Clock, Limit: mcpserver.NewLimiter[string](d.MaxCallsPerAccount), Busy: busyMessage,
	}}
	data := newDataTools(d, cp)
	servers := serversOf{newServer(e, data, accessRead), newServer(e, data, accessWrite), newServer(e, data, accessDeploy)}
	stream := byDeploy(cp.confirmed, servers.handler(0), servers.handler(deployRequestLimit))

	metadataURL := mcpserver.MetadataURLFor(d.Resource)
	held := holdUntilChecked(stream, mcpserver.Challenge(metadataURL, Scopes()))
	bearer := auth.RequireBearerToken(claimsVerifier(d.Resource, d.Issuer, d.Clock), &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: metadataURL, ClockSkew: mcpserver.ClockSkew, AllowMissingExpiration: true,
	})(held)
	return mcpserver.NameScopesInChallenge(Scopes(), bearer)
}

// serversOf are the three servers of the endpoint, by how much a token is shown.
type serversOf [3]*sdk.Server

// handler is the Streamable HTTP handler that gives a request the server its token's scope allows, with
// a request body limit (0 keeps the SDK's).
func (s serversOf) handler(maxBody int64) http.Handler {
	return sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		id, ok := identityFrom(r.Context())
		switch {
		case !ok:
			return nil
		case id.MayDeploy:
			return s[accessDeploy]
		case id.MayWrite:
			return s[accessWrite]
		}
		return s[accessRead]
	}, &sdk.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: maxBody})
}

// byDeploy sends a request from a token that may deploy to large, and every other request to normal. The
// scope is an unverified claim, so a token is only given large once the control plane has accepted it
// (see confirmedTokens). Until then it keeps the normal limit, and a forged token never leaves it.
func byDeploy(confirmed *confirmedTokens, normal, large http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := identityFrom(r.Context()); ok && id.MayDeploy && confirmed.isConfirmed(id.Key) {
			large.ServeHTTP(w, r)
			return
		}
		normal.ServeHTTP(w, r)
	})
}

// holdUntilChecked runs a POST with its response held back, so that a call the control plane refused
// the token for is answered 401 with the challenge, as the client needs to sign in again, instead of a
// 200 carrying a tool error. A JSON-RPC answer is held whole; an event stream starts forwarding as soon
// as it writes, because a long-lived stream never finishes while its client is still connected.
func holdUntilChecked(next http.Handler, challenge string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := identityFrom(r.Context())
		if !ok || r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		held := &heldResponse{real: w, header: http.Header{}, refused: func() bool { return id.state.tokenRefused.Load() }}
		next.ServeHTTP(held, r)
		if held.committed {
			return
		}
		if id.state.tokenRefused.Load() {
			w.Header().Set("WWW-Authenticate", challenge)
			utilities.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token", "message": ErrTokenRefused.Error()})
			return
		}
		held.release(w)
	})
}

// heldResponse buffers a response until it is released, except an event stream: that commits to the
// real writer on its first write or flush. A token the control plane refused is still buffered so the
// wrapper can replace it with a 401 challenge.
type heldResponse struct {
	real      http.ResponseWriter
	refused   func() bool
	header    http.Header
	status    int
	body      bytes.Buffer
	committed bool
}

func (h *heldResponse) Header() http.Header { return h.header }
func (h *heldResponse) WriteHeader(code int) {
	if h.status != 0 {
		return
	}
	h.status = code
	if h.streams() {
		h.commit()
	}
}
func (h *heldResponse) Write(p []byte) (int, error) {
	h.WriteHeader(http.StatusOK)
	if h.committed {
		n, err := h.real.Write(p)
		_ = http.NewResponseController(h.real).Flush()
		return n, err
	}
	return h.body.Write(p)
}

// Flush commits an event stream at its first flush and forwards later flushes; other responses are
// released whole.
func (h *heldResponse) Flush() {
	if !h.committed && h.streams() {
		h.commit()
	}
	if h.committed {
		_ = http.NewResponseController(h.real).Flush()
	}
}

// streams reports whether the response is an SSE stream that may be forwarded before the handler
// returns. A call that may still be refused the token is held whole.
func (h *heldResponse) streams() bool {
	if h.real == nil || (h.refused != nil && h.refused()) {
		return false
	}
	return strings.HasPrefix(strings.ToLower(h.header.Get("Content-Type")), "text/event-stream")
}

// commit copies the headers to the real writer and writes the status, then any buffered body.
func (h *heldResponse) commit() {
	if h.committed {
		return
	}
	h.committed = true
	for k, v := range h.header {
		h.real.Header()[k] = v
	}
	if h.status == 0 {
		h.status = http.StatusOK
	}
	h.real.WriteHeader(h.status)
	if h.body.Len() > 0 {
		_, _ = h.real.Write(h.body.Bytes())
		h.body.Reset()
	}
	_ = http.NewResponseController(h.real).Flush()
}

func (h *heldResponse) release(w http.ResponseWriter) {
	if h.committed {
		return
	}
	for k, v := range h.header {
		w.Header()[k] = v
	}
	if h.status == 0 {
		h.status = http.StatusOK
	}
	w.WriteHeader(h.status)
	_, _ = w.Write(h.body.Bytes())
}
