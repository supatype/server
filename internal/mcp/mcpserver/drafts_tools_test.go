package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSaveDraft(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `{}`)
	out := newRig(t, "editor", up, nil).ok(t, "save_draft", args{"model": "post", "id": "p1", "values": args{"body": "b"}})
	wantRequest{
		method: "POST", mode: "studio", path: "/studio/proxy/rest/v1/rpc/create_draft",
		header: map[string]string{"Content-Profile": "supatype"},
		body:   `{"model_table":"posts","record_id":"p1","data":{"body":"b"}}`,
	}.check(t, up.only(t))
	if string(out["status"]) != `"draft"` {
		t.Errorf("output = %s", out)
	}
}

func TestPublish(t *testing.T) {
	up := (&fakeUpstream{}).reply(204, ``).reply(200, `{"published":true}`)
	rig := newRig(t, "editor", up, nil)

	rig.ok(t, "publish", args{"model": "post", "id": "p1"})
	rig.ok(t, "publish", args{"model": "post", "id": "p1", "version": 3, "locales": []string{"en", "fr"}})

	wantRequest{
		method: "POST", mode: "studio", path: "/studio/proxy/rest/v1/rpc/publish",
		header: map[string]string{"Content-Profile": "supatype"},
		body:   `{"model_table":"posts","record_id":"p1"}`,
	}.check(t, up.requests[0])
	wantRequest{
		method: "POST", mode: "studio", path: "/studio/proxy/rest/v1/rpc/publish",
		header: map[string]string{"Content-Profile": "supatype"},
		body:   `{"model_table":"posts","record_id":"p1","version":3,"locales":["en","fr"]}`,
	}.check(t, up.requests[1])
}

func TestUnpublish(t *testing.T) {
	up := &fakeUpstream{}
	rig := newRig(t, "editor", up, nil)
	rig.ok(t, "unpublish", args{"model": "post", "id": "p1", "locales": []string{"en"}})
	wantRequest{
		method: "POST", mode: "studio", path: "/studio/proxy/rest/v1/rpc/unpublish",
		header: map[string]string{"Content-Profile": "supatype"},
		body:   `{"model_table":"posts","record_id":"p1","locales":["en"]}`,
	}.check(t, up.only(t))
}

func TestPreviewLink(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `{"code":"c","id":"l1","expiresAt":"2026-12-01T00:00:00Z","scope":"record"}`)
	rig := newRig(t, "editor", up, nil)

	out := rig.ok(t, "preview_link", args{"model": "post", "id": "p1", "ttl": 600})

	// Not the Studio proxy: the preview API takes the caller's own token, and no acting mode.
	wantRequest{
		method: "POST", mode: "", path: "/admin/preview-links",
		body: `{"model":"posts","recordId":"p1","scope":"record","ttl":600}`,
	}.check(t, up.only(t))
	if !strings.Contains(string(out["link"]), `"code":"c"`) {
		t.Errorf("output = %s", out)
	}

	up2 := (&fakeUpstream{}).reply(200, `{"code":"c"}`)
	newRig(t, "editor", up2, nil).ok(t, "preview_link", args{"model": "post", "id": "p1"})
	wantRequest{
		method: "POST", path: "/admin/preview-links", body: `{"model":"posts","recordId":"p1","scope":"record"}`,
	}.check(t, up2.only(t))
}

func TestListVersions(t *testing.T) {
	up := (&fakeUpstream{}).reply(200, `[{"id":"v2","status":"draft","version":2}]`)
	out := newRig(t, "viewer", up, nil).ok(t, "list_versions", args{"model": "post", "id": "p1"})
	wantRequest{
		method: "GET", mode: "studio",
		path: "/studio/proxy/rest/v1/posts_versions?order=version.desc&record_id=eq.p1" +
			"&select=id%2Cversion%2Cstatus%2Ccreated_at%2Ccreated_by%2Cpublished_locales%2Cscheduled_locales",
	}.check(t, up.only(t))
	if string(out["versions"]) != `[{"id":"v2","status":"draft","version":2}]` {
		t.Errorf("output = %s", out)
	}
}

func TestVersionsTableName(t *testing.T) {
	if got := versionsTable("posts"); got != "posts_versions" {
		t.Errorf("versionsTable = %q", got)
	}
}

func TestDraftsOnlyToolsRefuseAModelWithoutDrafts(t *testing.T) {
	up := &fakeUpstream{}
	rig := newRig(t, "admin", up, nil)
	for _, tool := range []string{"save_draft", "publish", "unpublish", "preview_link", "list_versions"} {
		msg := rig.fails(t, tool, argsFor(tool, "note"))
		if !strings.Contains(msg, "does not keep drafts") {
			t.Errorf("%s: message %q", tool, msg)
		}
	}
	if up.count() != 0 {
		t.Fatalf("a refused call reached the gateway: %+v", up.requests)
	}
}

func listedTools(t *testing.T, role string) map[string]*sdk.Tool {
	t.Helper()
	rig := newRig(t, role, &fakeUpstream{}, nil)
	res, err := rig.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*sdk.Tool{}
	for _, tool := range res.Tools {
		out[tool.Name] = tool
	}
	return out
}

func TestToolsByRole(t *testing.T) {
	reads := []string{"list_models", "describe_model", "list_records", "get_record", "list_versions"}
	writes := []string{"create_record", "update_record", "delete_record", "save_draft", "publish", "unpublish", "preview_link"}

	viewer := listedTools(t, "viewer")
	for _, name := range reads {
		if viewer[name] == nil {
			t.Errorf("a viewer must see %s", name)
		}
	}
	for _, name := range writes {
		if viewer[name] != nil {
			t.Errorf("a viewer must not see %s", name)
		}
	}
	for _, role := range []string{"editor", "admin", "developer"} {
		got := listedTools(t, role)
		for _, name := range append(append([]string{}, reads...), writes...) {
			if got[name] == nil {
				t.Errorf("%s must see %s", role, name)
			}
		}
	}
}

func TestViewerCannotCallAWriteToolEvenByName(t *testing.T) {
	up := &fakeUpstream{}
	rig := newRig(t, "viewer", up, nil)
	res, err := rig.cs.CallTool(context.Background(), &sdk.CallToolParams{
		Name: "delete_record", Arguments: args{"model": "note", "id": "a"},
	})
	if err == nil && !res.IsError {
		t.Fatal("a viewer called delete_record")
	}
	if up.count() != 0 {
		t.Fatal("the call reached the gateway")
	}
}

func TestToolDescriptionsAndAnnotations(t *testing.T) {
	tools := listedTools(t, "admin")
	for name, tool := range tools {
		if len(tool.Description) < 20 {
			t.Errorf("%s has no useful description: %q", name, tool.Description)
		}
		if strings.ContainsAny(name, "-. ") {
			t.Errorf("tool name %q must use underscores only", name)
		}
		if tool.Annotations == nil {
			t.Errorf("%s has no annotations", name)
		}
	}
	for _, name := range []string{"list_records", "get_record", "list_versions", "list_models", "describe_model"} {
		if !tools[name].Annotations.ReadOnlyHint {
			t.Errorf("%s is a read and must say so", name)
		}
	}
	for _, name := range []string{"delete_record", "unpublish"} {
		a := tools[name].Annotations
		if a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
			t.Errorf("%s must be marked destructive: %+v", name, a)
		}
	}
	for _, name := range []string{"create_record", "save_draft", "publish", "preview_link"} {
		a := tools[name].Annotations
		if a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
			t.Errorf("%s must be marked a write that is not destructive: %+v", name, a)
		}
	}
}

func TestCallsOverTheCapAreRefusedAtOnce(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	up := &fakeUpstream{hook: func(UpstreamRequest) {
		entered <- struct{}{}
		<-release
	}}
	rig := newRig(t, "editor", up, NewLimiter[Tenant](1))

	done := make(chan struct{})
	go func() {
		defer close(done)
		rig.call(t, "list_records", args{"model": "note"})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first call never reached the gateway")
	}

	start := time.Now()
	msg := rig.fails(t, "list_records", args{"model": "note"})
	if msg != "too many tool calls in flight for this project, retry shortly" {
		t.Errorf("message = %q", msg)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("a refused call must not wait for a slot")
	}

	close(release)
	<-done
	up.hook = nil
	rig.ok(t, "list_records", args{"model": "note"})

	rig.audit.mu.Lock()
	defer rig.audit.mu.Unlock()
	var throttled int
	for _, e := range rig.audit.entries {
		if e.Result == ResultThrottled {
			throttled++
		}
	}
	if throttled != 1 {
		t.Errorf("audit entries = %+v, want exactly one throttled", rig.audit.entries)
	}
}

func TestLimiterIsPerProject(t *testing.T) {
	l := NewLimiter[Tenant](1)
	relA, ok := l.Acquire("a")
	if !ok {
		t.Fatal("first call refused")
	}
	if _, ok := l.Acquire("a"); ok {
		t.Fatal("second call on the same project admitted")
	}
	relB, ok := l.Acquire("b")
	if !ok {
		t.Fatal("another project must not share the cap")
	}
	relA()
	relB()
	if _, ok := l.Acquire("a"); !ok {
		t.Fatal("a released slot must be reusable")
	}
	if NewLimiter[Tenant](0) != nil {
		t.Fatal("a cap below 1 means no limit")
	}
	var none *Limiter[Tenant]
	if _, ok := none.Acquire("a"); !ok {
		t.Fatal("no limiter admits everything")
	}
}
