package platformmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

const (
	// maxDeployRequest is the most a deploy call sends to the control plane: schema and function source.
	maxDeployRequest = 4 << 20
	// maxDeployAnswer is the most a deploy answer is read to: a plan carries source diffs and the SQL.
	maxDeployAnswer = 8 << 20
	// deployRequestLimit is the request body limit of a token that may deploy. A call carries up to
	// maxDeployRequest of source, which JSON escaping can grow, inside a JSON-RPC envelope. The account
	// and data tools of every other token keep the SDK's limit.
	deployRequestLimit = 2 * maxDeployRequest
)

// deployHandler is the handler of one deploy tool. Like every tool it runs under the call frame: one
// audit line whatever happened, a panic turned into a tool error, and the in-flight limit.
func (e tools) deployHandler(t deployTool) sdk.ToolHandler {
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		res, _ := guarded(e, req, t.name, func(id identity, entry *mcpserver.AuditEntry) (*sdk.CallToolResult, struct{}) {
			return e.runDeploy(ctx, id, t, req.Params.Arguments, entry), struct{}{}
		})
		return res, nil
	}
}

// runDeploy checks the arguments, makes the call and turns the answer into a result.
func (e tools) runDeploy(ctx context.Context, id identity, t deployTool, raw json.RawMessage, entry *mcpserver.AuditEntry) *sdk.CallToolResult {
	req, body, err := deployCallOf(t, raw)
	if err != nil {
		entry.Result = mcpserver.ResultDenied
		return mcpserver.ToolError(err)
	}
	if req.before != nil {
		if res := e.runBefore(ctx, id, *req.before, entry); res != nil {
			return res
		}
	}
	a, err := e.sendDeploy(ctx, id, req, body)
	if err != nil {
		return failed(id, entry, err)
	}
	return e.deployOutcome(id, t, a, entry)
}

// runBefore makes a call that must succeed before a tool's main request, such as an owner unlock.
// It returns nil when the call succeeded, and the tool error result otherwise.
func (e tools) runBefore(ctx context.Context, id identity, req deployRequest, entry *mcpserver.AuditEntry) *sdk.CallToolResult {
	body, err := encodedBodyOf(req)
	if err != nil {
		entry.Result = mcpserver.ResultDenied
		return mcpserver.ToolError(err)
	}
	a, err := e.sendDeploy(ctx, id, req, body)
	if err != nil {
		return failed(id, entry, err)
	}
	if a.status == http.StatusUnauthorized {
		return failed(id, entry, ErrTokenRefused)
	}
	if a.status < http.StatusOK || a.status >= http.StatusMultipleChoices {
		return failed(id, entry, deployRefusal(a))
	}
	if a.subject != "" {
		entry.Sub = a.subject
	}
	if err := confirmSubject(id, a.subject); err != nil {
		return failed(id, entry, err)
	}
	return nil
}

// sendDeploy calls the route as the caller, with the larger limits the deploy routes have.
func (e tools) sendDeploy(ctx context.Context, id identity, req deployRequest, body []byte) (answer, error) {
	header := http.Header{"Accept": {"application/json"}}
	if len(body) > 0 {
		header.Set("Content-Type", "application/json")
	}
	a, err := e.cp.do(ctx, outbound{
		method: req.method, target: targetFor(req.path, req.query), token: id.Token,
		body: body, header: header, maxBytes: maxDeployAnswer, long: req.long,
	})
	if errors.Is(err, mcpserver.ErrResponseTooLarge) {
		return answer{}, refusal{message: "The answer is larger than 8 MiB, which this tool cannot return. Ask for less, such as one function at a time."}
	}
	if req.long && errors.Is(err, context.DeadlineExceeded) {
		return answer{}, refusal{message: msgPlanTimedOut}
	}
	if err != nil {
		return answer{}, refusal{message: msgUnreachable}
	}
	return a, nil
}

// deployCallOf reads the arguments into a request and its encoded body, and refuses a call that would
// carry more than the control plane takes before anything is sent.
func deployCallOf(t deployTool, raw json.RawMessage) (deployRequest, []byte, error) {
	req, err := t.request(raw)
	if err != nil {
		return req, nil, err
	}
	body, err := encodedBodyOf(req)
	if err != nil {
		return req, nil, err
	}
	if limit := bodyLimitOf(req); len(body) > limit {
		return req, nil, fmt.Errorf("too_large: this call carries more than %d MiB. Send fewer files in one call: plan the changed files only, deploy one function at a time, or stage fewer site files", limit>>20)
	}
	return req, body, nil
}

// encodedBodyOf is the JSON body of a request, or nil when it carries none.
func encodedBodyOf(req deployRequest) ([]byte, error) {
	if req.body == nil {
		return nil, nil
	}
	body, err := encodedBody(req.body)
	if err != nil {
		return nil, errors.New("the request could not be encoded: " + err.Error())
	}
	return body, nil
}

// bodyLimitOf is the most a request's encoded body may be: the tool's own limit when it has one, else
// maxDeployRequest. It never exceeds what the request limit of the connection takes.
func bodyLimitOf(req deployRequest) int {
	if req.maxBody > 0 && req.maxBody < deployRequestLimit {
		return req.maxBody
	}
	return maxDeployRequest
}

// encodedBody is the JSON of a request body. It does not escape <, > and &, which json.Marshal would turn
// into \u003c, \u003e and \u0026: a page of HTML is sent as written, and the control plane reads the same text.
func encodedBody(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}
