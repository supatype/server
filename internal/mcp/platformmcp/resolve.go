package platformmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// defaultEnvironment is the environment a call that names none is for.
const defaultEnvironment = "production"

// plainIdentifier is the only shape a project or environment may take. Cloud's refs are st plus eight
// lowercase letters and digits, its slugs are lowercase words, dashes and eight hex digits, and its
// environment names are lowercase letters, digits, dashes and underscores, so every real one fits. Dots,
// slashes, backslashes, percent signs, whitespace and control characters do not, so no value can
// climb out of its path segment once it is placed in the relay route.
var plainIdentifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// projectArgs are the two arguments every platform data tool takes.
type projectArgs struct {
	Project     string `json:"project"`
	Environment string `json:"environment"`
}

// argsOf reads the project and environment a call names. A call that names no project is refused
// here, before anything is sent.
func argsOf(req *sdk.CallToolRequest) (projectArgs, error) {
	var a projectArgs
	if req.Params != nil && len(req.Params.Arguments) > 0 {
		if err := json.Unmarshal(req.Params.Arguments, &a); err != nil {
			return a, errors.New("the arguments must be a JSON object with a project")
		}
	}
	a.Project, a.Environment = strings.TrimSpace(a.Project), strings.TrimSpace(a.Environment)
	if a.Project == "" {
		return a, errors.New("project is required: pass the ref or slug that list_projects returned")
	}
	if a.Environment == "" {
		a.Environment = defaultEnvironment
	}
	for _, field := range []struct{ name, value string }{{"project", a.Project}, {"environment", a.Environment}} {
		if !plainIdentifier.MatchString(field.value) {
			return a, fmt.Errorf("%s %q is not valid: use the ref, slug or name exactly as list_projects returned it (letters, digits, dash and underscore only, up to 64 characters)", field.name, field.value)
		}
	}
	return a, nil
}

// callerResolver finds the caller of a data tool call: the person, as the control plane verifies them
// for the project the call names. It asks the project's gateway through the relay, as the project MCP
// does, and takes the tenant from the control plane's answer, never from the input.
func callerResolver(up relayUpstream) mcpserver.CallerResolver {
	return func(ctx context.Context, req *sdk.CallToolRequest) (mcpserver.Caller, error) {
		id, ok := callerOf(req)
		if !ok {
			return mcpserver.Caller{}, errors.New("no verified identity on this call")
		}
		args, err := argsOf(req)
		if err != nil {
			return mcpserver.Caller{}, err
		}
		return verifyCaller(ctx, up, id, args)
	}
}

// verifyCaller makes the verify call and turns what came back into a caller, or a refusal. A refusal
// that came after the control plane named the project is a RefusedCall, so it is counted for it.
func verifyCaller(ctx context.Context, up relayUpstream, id identity, args projectArgs) (mcpserver.Caller, error) {
	trace := &callTrace{}
	ident := mcpserver.Identity{Sub: id.Sub, ClientID: id.ClientID, Token: id.Token, Surface: mcpserver.SurfacePlatform}
	ident.Gateway = relayPath(args.Project, args.Environment)
	verifier := mcpserver.GatewayVerifier{Upstream: verifyView{next: up, claimed: id.Sub, trace: trace}}
	c, err := verifier.Verify(withTrace(ctx, trace), ident)
	if err != nil {
		return mcpserver.Caller{}, refusedOf(trace, id, err)
	}
	if trace.tenant == "" || trace.subject == "" || (id.Sub != "" && trace.subject != id.Sub) {
		return mcpserver.Caller{}, refusal{denied: true, message: "The account service did not confirm which project this is, or who you are. Ask the user to reconnect."}
	}
	c.Tenant, c.Sub = trace.tenant, trace.subject
	return c, nil
}

// refusedOf is the error a failed verify is answered with. The control plane's own refusal replaces
// the verifier's wording, and one that came with a verified tenant keeps it.
func refusedOf(trace *callTrace, id identity, err error) error {
	if trace.rejected {
		return ErrTokenRefused
	}
	if trace.refusal == nil {
		return err
	}
	if trace.tenant == "" {
		return trace.refusal
	}
	return &mcpserver.RefusedCall{Tenant: trace.tenant, Sub: orElse(trace.subject, id.Sub), ClientID: id.ClientID, Err: trace.refusal}
}

func orElse(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// verifyView is the Upstream of the one verify call. The gateway's verify answer names the project's
// own user, which is not the person's platform id, and the verifier checks the answer's subject
// against the token's. The control plane has already checked the token's subject: when it names the
// one the token claims (or the token claims none, as an opaque token does), the answer is read as
// naming it. Any other answer is left to fail the check.
type verifyView struct {
	next    relayUpstream
	claimed string
	trace   *callTrace
}

func (v verifyView) Do(ctx context.Context, req mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
	resp, err := v.next.Do(ctx, req)
	if err != nil || resp.Status != http.StatusOK {
		return resp, err
	}
	if v.trace.subject != "" && (v.claimed == "" || v.claimed == v.trace.subject) {
		resp.Body = withSub(resp.Body, v.claimed)
	}
	return resp, nil
}

// withSub sets the "sub" of a verify answer, leaving every other field as it was.
func withSub(body []byte, sub string) []byte {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return body
	}
	fields["sub"], _ = json.Marshal(sub)
	out, _ := json.Marshal(fields)
	return out
}
