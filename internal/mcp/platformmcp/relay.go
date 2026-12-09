package platformmcp

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// dataRoutes is where the control plane's data relay is, under the project and environment a call
// names: <dataRoutes>/<project>/<environment>/<gateway path>.
const dataRoutes = "/internal/mcp/data"

// maxRelayBody is the most a relayed answer is read to, as the project MCP reads a gateway's.
const maxRelayBody = mcpserver.DefaultMaxBody

// dataRefusals is what the agent is told for each refusal the relay makes before or instead of
// reaching the project. Each is the control plane's error code, and says what to do next.
var dataRefusals = map[string]string{
	"read_only":              "This connection was granted read access only. Ask the user to reconnect and allow changes.",
	"no_studio_role":         "The user has no Studio role in this project that allows this. Ask a project admin to give them access.",
	"cannot_elevate":         "The user's role in this project cannot act with elevated access. Retry without elevated: true.",
	"identity_link_required": "The user has not linked their account to a user of this project, so the platform MCP cannot act for them there yet, in any mode. Ask them to link their account in Studio (sign in to the project once), then try again.",
	"project_paused":         mcpserver.ErrProjectPaused.Error(),
	"project_unavailable":    "This project cannot serve requests right now. Try again shortly.",
	"invalid_acting_mode":    "The acting mode was refused. This is a server fault you cannot fix: tell the user.",
	"route_not_allowed":      "The platform MCP may not make that call to a project. This is a server fault you cannot fix: tell the user.",
}

// accountRefusals are the codes the relay shares with the account routes, which it answers before it
// has reached a project.
var accountRefusals = []string{"invalid_proof", "not_granted", "not_found", "ambiguous_project"}

// madeByRelay says whether an error code is one the control plane refuses with. A gateway answer that
// is an error carries its own codes, never one of these.
func madeByRelay(code string) bool {
	_, data := dataRefusals[code]
	return data || slices.Contains(accountRefusals, code)
}

// callTrace is what the control plane said about one call, recorded for the resolver that made it:
// the verified tenant and subject, and the refusal if there was one. It travels in the context of the
// verify call.
type callTrace struct {
	tenant   mcpserver.Tenant
	subject  string
	refusal  error
	rejected bool
}

type traceKey struct{}

func withTrace(ctx context.Context, t *callTrace) context.Context {
	return context.WithValue(ctx, traceKey{}, t)
}

func traceFrom(ctx context.Context) *callTrace {
	t, _ := ctx.Value(traceKey{}).(*callTrace)
	return t
}

// relayPath is the Gateway a platform caller carries: where its project and environment are served
// on the control plane. Both are escaped as one segment each.
func relayPath(project, environment string) string {
	return dataRoutes + "/" + url.PathEscape(project) + "/" + url.PathEscape(environment)
}

// relayUpstream is the Upstream of the data tools: each call goes to the control plane's data relay
// as the caller, with the platform proof, instead of to a project's gateway. It forwards the method,
// the body and the headers the relay allows, and nothing else of the request.
type relayUpstream struct{ cp controlPlane }

// relayedHeaders are the request headers the relay carries on to the gateway.
var relayedHeaders = []string{"Prefer", "Accept-Profile", "Content-Profile"}

// Do sends the call through the relay. A refusal the relay made is an error carrying what the agent
// is told; a 401 is the token's own refusal; any other answer is the gateway's, passed through.
func (u relayUpstream) Do(ctx context.Context, req mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
	a, err := u.cp.do(ctx, outbound{
		method: req.Method, target: req.Gateway + req.Path, token: req.Token,
		body: req.Body, header: relayHeaders(req), maxBytes: maxRelayBody,
	})
	if err != nil {
		return mcpserver.UpstreamResponse{}, relayDown(err)
	}
	if t := traceFrom(ctx); t != nil {
		t.tenant, t.subject = mcpserver.Tenant(a.tenant), a.subject
	}
	if err := relayRefusal(ctx, a); err != nil {
		return mcpserver.UpstreamResponse{}, err
	}
	return mcpserver.UpstreamResponse{Status: a.status, Header: a.header, Body: a.body}, nil
}

func relayHeaders(req mcpserver.UpstreamRequest) http.Header {
	h := http.Header{"Accept": {"application/json"}}
	for _, name := range relayedHeaders {
		if v := req.Header.Get(name); v != "" {
			h.Set(name, v)
		}
	}
	if len(req.Body) > 0 {
		h.Set("Content-Type", "application/json")
	}
	if req.ActingMode != "" {
		h.Set("X-Supatype-Acting-Mode", req.ActingMode)
	}
	return h
}

// relayDown is a call that did not get an answer. The agent is not told why: the cause is ours.
func relayDown(err error) error {
	if errors.Is(err, mcpserver.ErrResponseTooLarge) {
		return err
	}
	return mcpserver.ErrGatewayUnreachable
}

// relayRefusal is the error for an answer the relay made itself, nil for the gateway's own answer. A
// 401 can only be the person's token: the control plane turns a gateway's 401 into project_unavailable.
func relayRefusal(ctx context.Context, a answer) error {
	if a.status == http.StatusUnauthorized {
		rejectToken(ctx)
		return ErrTokenRefused
	}
	if a.status < http.StatusBadRequest {
		return nil
	}
	if !madeByRelay(a.code()) {
		return nil
	}
	err := refusalFor(a)
	if t := traceFrom(ctx); t != nil {
		t.refusal = err
	}
	return err
}

// rejectToken records that the control plane refused the token, so the client is answered 401 and
// signs in again, and tells the resolver that made the call.
func rejectToken(ctx context.Context) {
	if t := traceFrom(ctx); t != nil {
		t.rejected = true
	}
	if id, ok := identityFrom(ctx); ok {
		id.state.tokenRefused.Store(true)
	}
}
