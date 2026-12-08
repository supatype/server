// Package platformmcp is the platform MCP: account tools for the people who use Supatype itself, served
// at mcp.supatype.com. Like the project MCP it is a pure OAuth resource server. It holds no JWT secret
// and no database: it checks a token's claims without its signature, for a fast and correct 401, and
// sends the token to the control plane, which checks the signature, the live session and the person's
// organisations on every call.
package platformmcp

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/utilities"
)

const (
	// Path is where the Streamable HTTP endpoint is served.
	Path = "/mcp"
	// MetadataPath is the well-known prefix of RFC 9728 Protected Resource Metadata.
	MetadataPath = "/.well-known/oauth-protected-resource"
	// ResourceName is the name the metadata gives the resource.
	ResourceName = "Supatype"
)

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
		d.HTTP = &http.Client{
			Timeout:       defaultTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	meta := auth.ProtectedResourceMetadataHandler(metadataOf(d))
	mux.Handle(MetadataPath, meta)
	mux.Handle(MetadataPath+Path, meta)
	mux.Handle(Path, endpoint(d))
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

// MetadataURL is the metadata URL of a resource, built the way RFC 9728 section 3.1 says.
func MetadataURL(resource string) string {
	u, err := url.Parse(resource)
	if err != nil {
		return ""
	}
	u.Path = MetadataPath + strings.TrimRight(u.Path, "/")
	return u.String()
}

type stateKey struct{}

// endpoint is the protected endpoint. Stateless: every request is pre-checked and gets a server built
// for that caller, so no session outlives the token that opened it.
func endpoint(d Deps) http.Handler {
	cp := controlPlane{base: strings.TrimRight(d.ControlPlaneURL, "/"), key: d.ProofKey, http: d.HTTP, clock: d.Clock}
	limit := mcpserver.NewInFlightLimiter(d.MaxCallsPerAccount)
	stream := sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		id, ok := identityFrom(r.Context())
		st, _ := r.Context().Value(stateKey{}).(*callState)
		if !ok || st == nil {
			return nil
		}
		return newServer(toolEnv{cp: cp, audit: d.Audit, limit: limit, clock: d.Clock, state: st, id: id})
	}, &sdk.StreamableHTTPOptions{Stateless: true})

	challenge := mcpserver.Challenge(MetadataURL(d.Resource), Scopes())
	held := holdUntilChecked(stream, challenge)
	bearer := auth.RequireBearerToken(claimsVerifier(d.Resource, d.Issuer, d.Clock), &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: MetadataURL(d.Resource), ClockSkew: clockSkew, AllowMissingExpiration: true,
	})(held)
	return mcpserver.NameScopesInChallenge(Scopes(), bearer)
}

// holdUntilChecked runs a POST with its response held back, so that a call the control plane refused
// the token for is answered 401 with the challenge, as the client needs to sign in again, instead of a
// 200 carrying a tool error. A response is one JSON-RPC answer, so holding it costs no streaming.
func holdUntilChecked(next http.Handler, challenge string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := &callState{}
		r = r.WithContext(context.WithValue(r.Context(), stateKey{}, st))
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		held := &heldResponse{header: http.Header{}}
		next.ServeHTTP(held, r)
		if st.tokenRefused.Load() {
			w.Header().Set("WWW-Authenticate", challenge)
			utilities.WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token", "message": ErrTokenRefused.Error()})
			return
		}
		held.release(w)
	})
}

// heldResponse buffers a response until it is released.
type heldResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (h *heldResponse) Header() http.Header { return h.header }
func (h *heldResponse) WriteHeader(code int) {
	if h.status == 0 {
		h.status = code
	}
}
func (h *heldResponse) Write(b []byte) (int, error) {
	h.WriteHeader(http.StatusOK)
	return h.body.Write(b)
}

// Flush is a no-op: the response is sent whole on release.
func (h *heldResponse) Flush() {}

func (h *heldResponse) release(w http.ResponseWriter) {
	for k, v := range h.header {
		w.Header()[k] = v
	}
	if h.status == 0 {
		h.status = http.StatusOK
	}
	w.WriteHeader(h.status)
	_, _ = w.Write(h.body.Bytes())
}
