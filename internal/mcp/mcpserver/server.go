package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/utilities"
)

// Deps is everything the service is built from. Every outside dependency is an
// interface, so the service runs under test with fakes. None of them holds a
// project secret.
type Deps struct {
	Tenancy  Tenancy
	Verifier CallerVerifier
	Schema   SchemaSource
	Upstream Upstream
	Audit    Auditor
	// Usage meters tool calls per project. Nil meters nothing.
	Usage UsageCounter
	Clock func() time.Time
	// MaxConcurrentCalls caps tool calls in flight per project. Below 1 means
	// no cap.
	MaxConcurrentCalls int
}

type callerKey struct{}

// Handler assembles the service: /health, the Protected Resource Metadata, and
// the Streamable HTTP endpoint behind bearer authentication.
func Handler(d Deps) (http.Handler, error) {
	if d.Tenancy == nil || d.Verifier == nil || d.Audit == nil {
		return nil, errors.New("mcp: Tenancy, Verifier and Audit are required")
	}
	if d.Clock == nil {
		d.Clock = time.Now
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	registerMetadata(mux, d.Tenancy)
	mux.Handle(MCPPath, mcpEndpoint(d))
	return mux, nil
}

// mcpEndpoint is the protected endpoint. Stateless: every request is verified and
// gets a server built for that caller, so a role change shows in tools/list on
// the next call and no session can outlive the token that opened it.
//
// The order is what keeps projects apart. The project a request claims is only
// read (string work), the token's claims are checked against it (no call), and
// then the project's own gateway verifies the token and the Kong tenant
// signature. Only a request the gateway verified reaches a tool, so nothing is
// read, called, counted or audited for a project before then.
func mcpEndpoint(d Deps) http.Handler {
	ts := toolSet{
		schema: d.Schema, audit: d.Audit, clock: d.Clock, upstream: d.Upstream,
		limit: NewLimiter[Tenant](d.MaxConcurrentCalls), usage: d.Usage,
	}
	streamable := sdk.NewStreamableHTTPHandler(serverFor(ts), &sdk.StreamableHTTPOptions{Stateless: true})
	verified := requireCaller(d.Verifier, streamable)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := d.Tenancy.Project(r)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_tenant", err.Error())
			return
		}
		if !p.OnPlatformHost() {
			http.NotFound(w, r)
			return
		}
		bearer := auth.RequireBearerToken(claimsVerifier(p, d.Clock), &auth.RequireBearerTokenOptions{
			ResourceMetadataURL: p.MetadataURL(), ClockSkew: clockSkew,
		})(verified)
		NameScopesInChallenge(StudioScopes(), bearer).ServeHTTP(w, r)
	})
}

// serverFor builds the MCP server for the caller the gateway admitted. A request that carries no
// caller got past requireCaller by mistake, and gets no server.
func serverFor(ts toolSet) func(*http.Request) *sdk.Server {
	return func(r *http.Request) *sdk.Server {
		c, ok := r.Context().Value(callerKey{}).(Caller)
		if !ok {
			return nil
		}
		return newServer(ts, c)
	}
}

// requireCaller has the project's gateway verify the identity and refuses
// anyone it does not admit: a token proves who someone is, not that they may
// use this project.
func requireCaller(v CallerVerifier, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := identityFrom(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthenticated", "no verified identity")
			return
		}
		c, err := v.Verify(r.Context(), id)
		if err != nil {
			writeRefusal(w, id.Project, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, c)))
	})
}

// writeRefusal answers a request the gateway did not admit. A refused token is
// a 401 with the same challenge the bearer check sends, so the client signs in
// again; a user with no Studio role is a 403; a paused or unreachable project is
// a 503 that says so; anything else is a 503.
func writeRefusal(w http.ResponseWriter, p Project, err error) {
	switch {
	case errors.Is(err, ErrTokenRefused):
		w.Header().Set("WWW-Authenticate", Challenge(p.MetadataURL(), StudioScopes()))
		writeJSONError(w, http.StatusUnauthorized, "invalid_token", err.Error())
	case errors.Is(err, ErrNotMember):
		writeJSONError(w, http.StatusForbidden, "not_a_member", err.Error())
	case errors.Is(err, ErrProjectPaused):
		writeJSONError(w, http.StatusServiceUnavailable, "project_paused", ErrProjectPaused.Error())
	case errors.Is(err, ErrGatewayUnreachable):
		writeJSONError(w, http.StatusServiceUnavailable, "gateway_unreachable", ErrGatewayUnreachable.Error())
	default:
		writeJSONError(w, http.StatusServiceUnavailable, "gateway_unavailable", ErrGatewayUnavailable.Error())
	}
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	utilities.WriteJSON(w, status, map[string]string{"error": code, "message": message})
}
