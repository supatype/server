package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/modes"
)

const testToken = "tok-very-secret"

// fakeUpstream records every request and answers from a queue, or with an empty
// 200 once the queue is used up.
type fakeUpstream struct {
	mu       sync.Mutex
	requests []UpstreamRequest
	replies  []UpstreamResponse
	hook     func(UpstreamRequest)
}

func (f *fakeUpstream) Do(_ context.Context, req UpstreamRequest) (UpstreamResponse, error) {
	if f.hook != nil {
		f.hook(req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if len(f.replies) == 0 {
		return UpstreamResponse{Status: http.StatusOK, Body: []byte(`[]`)}, nil
	}
	r := f.replies[0]
	f.replies = f.replies[1:]
	return r, nil
}

func (f *fakeUpstream) reply(status int, body string) *fakeUpstream {
	f.replies = append(f.replies, UpstreamResponse{Status: status, Body: []byte(body)})
	return f
}

func (f *fakeUpstream) only(t *testing.T) UpstreamRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) != 1 {
		t.Fatalf("upstream saw %d requests, want 1: %+v", len(f.requests), f.requests)
	}
	return f.requests[0]
}

func (f *fakeUpstream) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// dataModels are the models the data tool tests run against: one that keeps
// drafts and has the default key, one that does not and has its own.
func dataModels() StaticSchemaSource {
	return StaticSchemaSource{
		{
			ModelSummary: ModelSummary{Name: "post", Versions: true, Drafts: true},
			Table:        "posts",
			Fields: []FieldSummary{
				{Name: "id", Type: "uuid", Required: true}, {Name: "title", Type: "text", Required: true},
				{Name: "status", Type: "text"}, {Name: "body", Type: "text"},
			},
		},
		{
			ModelSummary: ModelSummary{Name: "note"},
			Table:        "notes", PrimaryKey: "slug",
			Fields: []FieldSummary{
				{Name: "slug", Type: "text", Required: true}, {Name: "text", Type: "text"}, {Name: "rank", Type: "integer"},
			},
		},
	}
}

type dataRig struct {
	cs    *sdk.ClientSession
	up    *fakeUpstream
	audit *recordingAuditor
}

// newRig connects an in-memory MCP client to a server built for a caller with
// the given Studio role, with the fake upstream behind it.
func newRig(t *testing.T, role string, up *fakeUpstream, lim *Limiter[Tenant]) *dataRig {
	t.Helper()
	return newRigOver(t, dataModels(), role, up, lim)
}

// newRigOver is newRig over the given models.
func newRigOver(t *testing.T, models SchemaSource, role string, up *fakeUpstream, lim *Limiter[Tenant]) *dataRig {
	t.Helper()
	perms, ok := permsFor(role)
	if !ok {
		t.Fatalf("unknown role %q", role)
	}
	aud := &recordingAuditor{}
	ts := toolSet{schema: models, audit: aud, clock: time.Now, upstream: up, limit: lim}
	id := Identity{Project: projectOf(testTenant), Sub: "u1", ClientID: "client-1", Token: testToken, TenantHeaders: kongHeaders(testTenant)}
	c := Caller{Identity: id, Role: role, Perms: perms}
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := newServer(ts, c).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return &dataRig{cs: cs, up: up, audit: aud}
}

func (r *dataRig) call(t *testing.T, tool string, args map[string]any) *sdk.CallToolResult {
	t.Helper()
	res, err := r.cs.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", tool, err)
	}
	return res
}

// ok calls a tool and fails the test if it answers with a tool error.
func (r *dataRig) ok(t *testing.T, tool string, args map[string]any) map[string]json.RawMessage {
	t.Helper()
	res := r.call(t, tool, args)
	if res.IsError {
		t.Fatalf("%s failed: %s", tool, textOf(res))
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s structured output %s: %v", tool, raw, err)
	}
	return out
}

// fails calls a tool that must answer with a tool error and returns its text.
func (r *dataRig) fails(t *testing.T, tool string, args map[string]any) string {
	t.Helper()
	res := r.call(t, tool, args)
	if !res.IsError {
		t.Fatalf("%s must be a tool error, got %s", tool, textOf(res))
	}
	return textOf(res)
}

func textOf(res *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// wantRequest checks everything that identifies an upstream request: method,
// path with query, the caller's token, the acting mode and the headers that
// matter to PostgREST, and the body as compact JSON in the order it is written.
type wantRequest struct {
	method, path, mode, body string
	header                   map[string]string
}

func (w wantRequest) check(t *testing.T, got UpstreamRequest) {
	t.Helper()
	if got.Method != w.method || got.Path != w.path {
		t.Errorf("request = %s %s, want %s %s", got.Method, got.Path, w.method, w.path)
	}
	if got.ActingMode != w.mode {
		t.Errorf("acting mode = %q, want %q", got.ActingMode, w.mode)
	}
	if got.Token != testToken || got.Gateway != projectOf(testTenant).Gateway {
		t.Errorf("token %q gateway %q: the caller's own token and project gateway must be used", got.Token, got.Gateway)
	}
	if got.TenantHeaders.Get(modes.TenantSigHeader) != kongSig(testTenant) {
		t.Errorf("tenant headers %v: the Kong tenant headers must be forwarded", got.TenantHeaders)
	}
	for k, v := range w.header {
		if got.Header.Get(k) != v {
			t.Errorf("header %s = %q, want %q", k, got.Header.Get(k), v)
		}
	}
	for _, k := range []string{"Accept-Profile", "Content-Profile", "Prefer"} {
		if _, want := w.header[k]; !want && got.Header.Get(k) != "" {
			t.Errorf("unexpected header %s = %q", k, got.Header.Get(k))
		}
	}
	if w.body == "" {
		if len(got.Body) != 0 {
			t.Errorf("body = %s, want none", got.Body)
		}
		return
	}
	var a, b bytes.Buffer
	if json.Compact(&a, got.Body) != nil || json.Compact(&b, []byte(w.body)) != nil {
		t.Fatalf("body %s or want %s is not JSON", got.Body, w.body)
	}
	if a.String() != b.String() {
		t.Errorf("body = %s, want %s", got.Body, w.body)
	}
}
