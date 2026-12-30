package appmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// actingMode is always the app's own: the gateway mints from the caller's claims and PostgREST
// runs under the app's access rules. There is no Studio mode and no elevation on this surface.
const actingMode = "self"

// toolSet is what the tools of one server need.
type toolSet struct {
	gw     gatewayClient
	audit  mcpserver.Auditor
	usage  mcpserver.SurfaceCounter
	clock  func() time.Time
	limits *callLimits
	// keys is where the gateway key comes from, for signing list cursors. Nil leaves cursors off.
	keys mcpserver.GatewayKeys
	// caps are the limits this call is held to: the project's own, within the platform ceiling.
	caps Limits
	// client is the context of the HTTP request the call came in, which ends when the agent hangs up. The
	// SDK runs a tool on a context of its own that does not. Nil ties a call to nothing, as for a gateway from
	// before the line: it stops a write that is running when its caller goes, and may skip its after hook.
	client context.Context
}

// toolSpec is one tool: how it is described to a client and what it does. model and op say what a
// call acts on, for the audit line.
type toolSpec struct {
	name        string
	title       string
	description string
	hints       *sdk.ToolAnnotations
	schema      schema
	// output is the schema of the structured answer, nil for a tool that does not declare one.
	output schema
	model  string
	op     string
	run    func(ctx context.Context, args toolArgs) (any, error)
}

// hints builds the annotations a client shows before it asks to run a tool. The MCP default for a
// write is destructive, so a tool that is not says so.
func hints(readOnly, destructive, idempotent bool) *sdk.ToolAnnotations {
	closed := false
	a := &sdk.ToolAnnotations{ReadOnlyHint: readOnly, IdempotentHint: idempotent && !readOnly, OpenWorldHint: &closed}
	if !readOnly {
		a.DestructiveHint = &destructive
	}
	return a
}

// add registers the tool on the server, behind the guard every call runs under.
func (ts toolSet) add(s *sdk.Server, c mcpserver.Caller, spec toolSpec) {
	tool := mcpserver.NewTool(spec.name, spec.title, spec.description, spec.hints)
	tool.InputSchema = spec.schema
	if spec.output != nil {
		tool.OutputSchema = spec.output
	}
	s.AddTool(tool, func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		ctx, done := ts.whileConnected(ctx)
		defer done()
		return ts.invoke(withCallInput(ctx, req), c, spec, req.Params.Arguments), nil
	})
}

// whileConnected ends ctx when the agent hangs up, so its call leaves the gateway's line, or stops, instead
// of taking a turn for nobody.
func (ts toolSet) whileConnected(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	if ts.client == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(ts.client, cancel)
	return ctx, func() { stop(); cancel() }
}

// invoke runs one tool call under the rules every call follows: it is counted for the project, a
// user or project over a cap is turned away at once, a panic becomes a tool error, and one audit
// line is written whatever happened. The arguments are checked by the tool itself.
func (ts toolSet) invoke(ctx context.Context, c mcpserver.Caller, spec toolSpec, raw json.RawMessage) (res *sdk.CallToolResult) {
	if ts.usage != nil {
		ts.usage.CountSurface(c.Tenant, mcpserver.SurfaceApp)
	}
	start := ts.clock()
	entry := mcpserver.AuditEntry{
		Sub: c.Sub, ClientID: c.ClientID, Tenant: c.Tenant, Tool: spec.name, ActingMode: actingMode,
		Surface: mcpserver.SurfaceApp, Model: spec.model, Operation: spec.op, Result: mcpserver.ResultOK,
	}
	defer func() {
		if recover() != nil {
			res, entry.Result = mcpserver.ToolError(fmt.Errorf("internal error in %s", spec.name)), mcpserver.ResultError
		}
		entry.Duration = ts.clock().Sub(start)
		ts.audit.Record(entry)
	}()

	admitted, refused := ts.limits.admit(c, start, ts.caps)
	if refused != "" {
		entry.Result = mcpserver.ResultThrottled
		return mcpserver.ToolError(errors.New(refused))
	}
	defer admitted.release()

	out, err := runSpec(ctx, spec, raw)
	if n, ok := out.(auditNoter); ok {
		records, outcomes := n.auditNote()
		entry.Records, entry.Outcomes = records, strings.Join(outcomes, ",")
	}
	var pending pendingInput
	if errors.As(err, &pending) {
		// The person is being asked: nothing has run, and this is not a failure.
		entry.Result = resultAwaiting
		return pending.result
	}
	if err != nil {
		entry.Result = resultOf(err)
		if entry.Result == mcpserver.ResultThrottled {
			admitted.uncount()
		}
		return mcpserver.ToolError(err)
	}
	return toolResult(out)
}

func runSpec(ctx context.Context, spec toolSpec, raw json.RawMessage) (any, error) {
	args, err := parseArgs(raw)
	if err != nil {
		return nil, err
	}
	return spec.run(ctx, args)
}

// auditNoter is an answer that tells the audit line more than the tool and the result: a _bulk call says
// how many records it held and what became of each. It may come back beside an error.
type auditNoter interface {
	auditNote() (records int, outcomes []string)
}

// textResult is an answer given as text alone, for one that cannot carry its structured form.
type textResult interface{ text() string }

// resultOf is how a failed call is audited: a call the gateway's line refused is throttled, any other
// refusal by the gateway is a denial, and anything else an error.
func resultOf(err error) string {
	var ge *gatewayError
	switch {
	case !errors.As(err, &ge):
		return mcpserver.ResultError
	case ge.NoTurn:
		return mcpserver.ResultThrottled
	case ge.Status == 401 || ge.Status == 403:
		return mcpserver.ResultDenied
	}
	return mcpserver.ResultError
}

// toolResult answers with the output as structured content and, for a client that reads only
// text, the same JSON as text. Record data is only ever in these fields, never in a description.
func toolResult(out any) *sdk.CallToolResult {
	if custom, ok := out.(customAnswer); ok {
		return custom.result()
	}
	if t, ok := out.(textResult); ok {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: t.text()}}}
	}
	text, err := json.Marshal(out)
	if err != nil {
		return mcpserver.ToolError(fmt.Errorf("encode the result: %w", err))
	}
	if len(text) > maxOutputBytes {
		return mcpserver.ToolError(errors.New(overCapMessage(len(text))))
	}
	return &sdk.CallToolResult{StructuredContent: out, Content: []sdk.Content{&sdk.TextContent{Text: string(text)}}}
}
