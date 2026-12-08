package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/studioauth"
)

// toolSet is what the tools of one server need.
type toolSet struct {
	schema   SchemaSource
	audit    Auditor
	clock    func() time.Time
	upstream Upstream
	// limit caps the calls in flight per project. Nil means no cap.
	limit *Limiter[Tenant]
	// usage counts calls per project for metering. Nil counts nothing.
	usage UsageCounter
}

// toolSpec is a tool and the capability that shows it. A caller whose role does
// not hold the capability never sees the tool in tools/list.
type toolSpec struct {
	name    string
	allowed func(studioauth.StudioPermissions) bool
	add     func(s *sdk.Server, ts toolSet, c Caller)
}

func canRead(p studioauth.StudioPermissions) bool  { return p.Read }
func canWrite(p studioauth.StudioPermissions) bool { return p.Write }

// toolSpecs is every tool this service offers. Names use underscores only.
var toolSpecs = []toolSpec{
	{name: "list_models", allowed: canRead, add: addListModels},
	{name: "describe_model", allowed: canRead, add: addDescribeModel},
	{name: "list_records", allowed: canRead, add: addListRecords},
	{name: "get_record", allowed: canRead, add: addGetRecord},
	{name: "list_versions", allowed: canRead, add: addListVersions},
	{name: "create_record", allowed: canWrite, add: addCreateRecord},
	{name: "update_record", allowed: canWrite, add: addUpdateRecord},
	{name: "delete_record", allowed: canWrite, add: addDeleteRecord},
	{name: "save_draft", allowed: canWrite, add: addSaveDraft},
	{name: "publish", allowed: canWrite, add: addPublish},
	{name: "unpublish", allowed: canWrite, add: addUnpublish},
	{name: "preview_link", allowed: canWrite, add: addPreviewLink},
}

// schemaCache keeps the schemas the SDK infers and resolves, shared by every server, since one is
// built per request.
var schemaCache = sdk.NewSchemaCache()

// newServer builds the MCP server for one caller, with only the tools their
// capability set allows.
func newServer(ts toolSet, c Caller) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "supatype-project-mcp", Version: "0.1.0"}, &sdk.ServerOptions{SchemaCache: schemaCache})
	for _, spec := range toolSpecs {
		if spec.allowed(c.Perms) {
			spec.add(s, ts, c)
		}
	}
	return s
}

// elevation is the acting-mode choice every tool input carries. It is embedded, so its field
// reads as a property of the tool's own input and is promoted to it in Go.
type elevation struct {
	Elevated *bool `json:"elevated,omitempty" jsonschema:"true acts as the service role and needs elevatedSql. false acts in Studio mode. Omit for your role default"`
}

// modelRef names the model a data tool works on, embedded the same way as elevation.
type modelRef struct {
	Model string `json:"model" jsonschema:"the model name, as list_models returns it"`
}

type listModelsInput struct {
	elevation
}

type listModelsOutput struct {
	Models []ModelSummary `json:"models"`
}

type describeModelInput struct {
	Name string `json:"name" jsonschema:"the model name, as list_models returns it"`
	elevation
}

func addListModels(s *sdk.Server, ts toolSet, c Caller) {
	tool := NewTool("list_models", "List models", "List the models in this project.", annotations(true, false))
	sdk.AddTool(s, tool, guarded(ts, c, "list_models", OpRead,
		func(in listModelsInput) *bool { return in.Elevated },
		func(ctx context.Context, in listModelsInput, _ string) (listModelsOutput, error) {
			models, err := ts.schema.Models(ctx, c)
			return listModelsOutput{Models: models}, err
		}))
}

func addDescribeModel(s *sdk.Server, ts toolSet, c Caller) {
	tool := NewTool("describe_model", "Describe a model",
		"Describe one model: its table, key column, fields, and whether it keeps versions and drafts.",
		annotations(true, false))
	sdk.AddTool(s, tool, guarded(ts, c, "describe_model", OpRead,
		func(in describeModelInput) *bool { return in.Elevated },
		func(ctx context.Context, in describeModelInput, _ string) (ModelDetail, error) {
			return ts.schema.Model(ctx, c, in.Name)
		}))
}

// guarded wraps a tool body with the rules every call follows: the call is
// counted for the project (see UsageCounter), a project already at its cap of
// calls in flight is turned away at once, the acting mode is decided from the
// caller's role (a refusal is a tool error, not a panic or a silent downgrade),
// a panic in the body becomes a tool error, and one audit line is written
// whatever happened. The body is told the acting mode to forward.
func guarded[In, Out any](
	ts toolSet, c Caller, tool string, op Operation,
	elevated func(In) *bool,
	body func(context.Context, In, string) (Out, error),
) sdk.ToolHandlerFor[In, Out] {
	frame := Frame[Tenant]{Audit: ts.audit, Clock: ts.clock, Limit: ts.limit, Busy: busyMessage}
	return func(ctx context.Context, _ *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
		ts.count(c.Tenant)
		res, out := Guard(frame, c.Tenant, newEntry(c, tool), func(entry *AuditEntry) (*sdk.CallToolResult, Out) {
			return runBody(c, op, elevated(in), entry, func(mode string) (Out, error) { return body(ctx, in, mode) })
		})
		return res, out, nil
	}
}

// Frame is what every tool call of a service runs inside: one audit line whatever happened, a panic
// turned into a tool error, and a key already at its cap of calls in flight turned away at once.
// Busy is what a refused call is told. A nil Limit admits every call.
type Frame[K comparable] struct {
	Audit Auditor
	Clock func() time.Time
	Limit *Limiter[K]
	Busy  string
}

// Guard runs body inside the frame for the key. The body fills in the entry (result, acting mode,
// the verified subject) and returns the tool result, which is nil when it answered with output.
func Guard[K comparable, Out any](
	f Frame[K], key K, entry AuditEntry, body func(*AuditEntry) (*sdk.CallToolResult, Out),
) (res *sdk.CallToolResult, out Out) {
	start := f.Clock()
	defer func() {
		if recover() != nil {
			var zero Out
			res, out, entry.Result = ToolError(fmt.Errorf("internal error in %s", entry.Tool)), zero, ResultError
		}
		entry.Duration = f.Clock().Sub(start)
		f.Audit.Record(entry)
	}()
	giveBack, admitted := f.Limit.Acquire(key)
	if !admitted {
		entry.Result = ResultThrottled
		return ToolError(errors.New(f.Busy)), out
	}
	defer giveBack()
	return body(&entry)
}

// runBody decides the acting mode and runs the body in it, recording the mode
// and the result on the audit entry.
func runBody[Out any](
	c Caller, op Operation, elevated *bool, entry *AuditEntry,
	body func(mode string) (Out, error),
) (*sdk.CallToolResult, Out) {
	var zero Out
	mode, err := ResolveActingMode(c.Perms, op, elevated)
	entry.ActingMode = mode
	if err != nil {
		entry.Result = ResultDenied
		return ToolError(err), zero
	}
	out, err := body(mode)
	if err != nil {
		entry.Result = ResultError
		return ToolError(err), zero
	}
	return nil, out
}

// count meters one call for the project, when metering is on.
func (ts toolSet) count(t Tenant) {
	if ts.usage != nil {
		ts.usage.Count(t)
	}
}

func newEntry(c Caller, tool string) AuditEntry {
	return AuditEntry{Sub: c.Sub, ClientID: c.ClientID, Tenant: c.Tenant, Tool: tool, Result: ResultOK}
}

// ToolError reports a failure inside the result, where the agent can read it and
// correct itself, rather than as a protocol error.
func ToolError(err error) *sdk.CallToolResult {
	return &sdk.CallToolResult{
		IsError: true,
		Content: []sdk.Content{&sdk.TextContent{Text: err.Error()}},
	}
}
