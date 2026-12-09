package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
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
	// surface is the MCP the tools serve, on audit lines and for the acting mode default. Empty is the
	// project MCP's Studio surface.
	surface Surface
}

// toolSpec is a tool and the capability that shows it. A caller whose role does
// not hold the capability never sees the tool in tools/list.
type toolSpec struct {
	name    string
	allowed func(studioauth.StudioPermissions) bool
	add     func(r registrar)
	// writes is whether the tool changes data.
	writes bool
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
	{name: "create_record", allowed: canWrite, add: addCreateRecord, writes: true},
	{name: "update_record", allowed: canWrite, add: addUpdateRecord, writes: true},
	{name: "delete_record", allowed: canWrite, add: addDeleteRecord, writes: true},
	{name: "save_draft", allowed: canWrite, add: addSaveDraft, writes: true},
	{name: "publish", allowed: canWrite, add: addPublish, writes: true},
	{name: "unpublish", allowed: canWrite, add: addUnpublish, writes: true},
	{name: "preview_link", allowed: canWrite, add: addPreviewLink, writes: true},
}

// schemaCache keeps the schemas the SDK infers and resolves, shared by every server, since one is
// built per request.
var schemaCache = sdk.NewSchemaCache()

// newServer builds the MCP server for one caller, with only the tools their
// capability set allows.
func newServer(ts toolSet, c Caller) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "supatype-project-mcp", Version: "0.1.0"}, &sdk.ServerOptions{SchemaCache: schemaCache})
	r := registrar{s: s, ts: ts, resolve: fixedCaller(c)}
	for _, spec := range toolSpecs {
		if spec.allowed(c.Perms) {
			spec.add(r)
		}
	}
	return s
}

// CallerResolver names the caller of one tool call. The project MCP knows its caller before the
// call, so a request fixes it; the platform MCP learns the project from the call's own input, so it
// resolves the caller there. A refusal is answered as a tool error and the tool body never runs.
type CallerResolver func(ctx context.Context, req *sdk.CallToolRequest) (Caller, error)

func fixedCaller(c Caller) CallerResolver {
	return func(context.Context, *sdk.CallToolRequest) (Caller, error) { return c, nil }
}

// registrar is what a tool registers itself with: the server, what the tools need, how the caller
// of a call is found, and whether the tool also takes the project it acts on.
type registrar struct {
	s        *sdk.Server
	ts       toolSet
	resolve  CallerResolver
	platform bool
}

// DataDeps is what the data tools need, for a service that registers them itself.
type DataDeps struct {
	Schema   SchemaSource
	Audit    Auditor
	Clock    func() time.Time
	Upstream Upstream
	// Limit caps the calls in flight per project. Nil means no cap.
	Limit *Limiter[Tenant]
	// Usage counts calls per project for metering. Nil counts nothing.
	Usage UsageCounter
	// ReadOnly leaves out the tools that change data, for a caller whose token can only read.
	ReadOnly bool
}

// RegisterPlatformDataTools adds every data tool to the server for the platform MCP. The caller is
// resolved per call, every tool takes a required project and an optional environment, and no tool is
// held back by role: the project is unknown until a call names it, so a role that lacks the
// capability is refused at call time instead. ReadOnly holds the write tools back, for a token that
// cannot write.
func RegisterPlatformDataTools(s *sdk.Server, d DataDeps, resolve CallerResolver) {
	ts := toolSet{schema: d.Schema, audit: d.Audit, clock: d.Clock, upstream: d.Upstream, limit: d.Limit, usage: d.Usage, surface: SurfacePlatform}
	r := registrar{s: s, ts: ts, resolve: resolve, platform: true}
	for _, spec := range toolSpecs {
		if !spec.writes || !d.ReadOnly {
			spec.add(r)
		}
	}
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

func addListModels(r registrar) {
	register(r, toolDef[listModelsInput, listModelsOutput]{
		name:        "list_models",
		title:       "List models",
		description: "List the models in this project.",
		hints:       annotations(true, false),
		op:          OpRead,
		elevated:    func(in listModelsInput) *bool { return in.Elevated },
		run: func(ctx context.Context, c Caller, _ listModelsInput, _ string) (listModelsOutput, error) {
			models, err := r.ts.schema.Models(ctx, c)
			return listModelsOutput{Models: models}, err
		},
	})
}

func addDescribeModel(r registrar) {
	register(r, toolDef[describeModelInput, ModelDetail]{
		name:        "describe_model",
		title:       "Describe a model",
		description: "Describe one model: its table, key columns, fields, and whether it keeps versions and drafts.",
		hints:       annotations(true, false),
		op:          OpRead,
		elevated:    func(in describeModelInput) *bool { return in.Elevated },
		run: func(ctx context.Context, c Caller, in describeModelInput, _ string) (ModelDetail, error) {
			return r.ts.schema.Model(ctx, c, in.Name)
		},
	})
}

// guarded wraps a tool body with the rules every call follows: the caller of the call is resolved
// (a refusal is a tool error and is audited, with no project to count or cap), the call is counted
// for the project (see UsageCounter), a project already at its cap of calls in flight is turned away
// at once, the acting mode is decided from the caller's role (a refusal is a tool error, not a panic
// or a silent downgrade), a panic in the body becomes a tool error, and one audit line is written
// whatever happened. The body is told the caller and the acting mode to forward.
func guarded[In, Out any](
	ts toolSet, resolve CallerResolver, tool string, op Operation,
	elevated func(In) *bool,
	body func(context.Context, Caller, In, string) (Out, error),
) sdk.ToolHandlerFor[In, Out] {
	frame := Frame[Tenant]{Audit: ts.audit, Clock: ts.clock, Limit: ts.limit, Busy: busyMessage}
	return func(ctx context.Context, req *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
		var zero Out
		c, err := resolve(ctx, req)
		if err != nil {
			return ts.refused(tool, err), zero, nil
		}
		ts.count(c.Tenant)
		res, out := Guard(frame, c.Tenant, ts.entry(c, tool), func(entry *AuditEntry) (*sdk.CallToolResult, Out) {
			return runBody(c, op, ts.elevation(elevated(in)), entry, func(mode string) (Out, error) { return body(ctx, c, in, mode) })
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

func (ts toolSet) entry(c Caller, tool string) AuditEntry {
	return AuditEntry{Sub: c.Sub, ClientID: c.ClientID, Tenant: c.Tenant, Tool: tool, Result: ResultOK, Surface: ts.surface}
}

// RefusedCall is what a CallerResolver answers when the project was verified and the call was refused
// all the same (a paused project, a role without access). The project is known, so the call is
// counted for it and the audit line names it, as for any call that reached a verified project.
type RefusedCall struct {
	Tenant   Tenant
	Sub      string
	ClientID string
	Err      error
}

func (r *RefusedCall) Error() string { return r.Err.Error() }
func (r *RefusedCall) Unwrap() error { return r.Err }

// refused answers a call whose caller could not be resolved, with one audit line. Only a refusal
// that names a verified project is counted.
func (ts toolSet) refused(tool string, err error) *sdk.CallToolResult {
	entry := AuditEntry{Tool: tool, Result: ResultDenied, Surface: ts.surface}
	var rc *RefusedCall
	if errors.As(err, &rc) {
		entry.Sub, entry.ClientID, entry.Tenant = rc.Sub, rc.ClientID, rc.Tenant
		ts.count(rc.Tenant)
	}
	ts.audit.Record(entry)
	return ToolError(err)
}

// elevation is the acting mode a call asks for. The platform MCP never elevates unless the call says
// so (F3), where the project MCP lets a role default decide.
func (ts toolSet) elevation(asked *bool) *bool {
	if asked == nil && ts.surface == SurfacePlatform {
		return new(bool)
	}
	return asked
}

// ToolError reports a failure inside the result, where the agent can read it and
// correct itself, rather than as a protocol error.
func ToolError(err error) *sdk.CallToolResult {
	return &sdk.CallToolResult{
		IsError: true,
		Content: []sdk.Content{&sdk.TextContent{Text: err.Error()}},
	}
}

// platformSchemas holds each tool's input schema with project and environment merged in, built once
// per tool and type. The schemas are never changed after they are built.
var platformSchemas sync.Map

// inputSchema is the schema a tool takes. The platform MCP's tools take the project they act on and
// the environment of it, in front of the tool's own properties.
func (r registrar) inputSchema(base *jsonschema.Schema) *jsonschema.Schema {
	if !r.platform {
		return base
	}
	if s, ok := platformSchemas.Load(base); ok {
		return s.(*jsonschema.Schema)
	}
	s, _ := platformSchemas.LoadOrStore(base, withProject(base))
	return s.(*jsonschema.Schema)
}

// withProject copies an input schema and adds the properties every platform tool takes.
func withProject(base *jsonschema.Schema) *jsonschema.Schema {
	merged := *base
	merged.Properties = map[string]*jsonschema.Schema{
		"project":     {Type: "string", Description: "the project, as list_projects returns it: its ref or slug"},
		"environment": {Type: "string", Description: "the environment of the project. Default production"},
	}
	for name, prop := range base.Properties {
		merged.Properties[name] = prop
	}
	merged.Required = append([]string{"project"}, base.Required...)
	return &merged
}
