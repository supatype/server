package gateway

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// publishManifest is appManifest plus the models a publish is judged against: Post is versioned and
// publishable, Page is versioned but has no publish, Memo offers publish on a model with no versions,
// and Secret is not exposed at all.
func publishManifest() *proxy.RouteManifest {
	m := appManifest()
	fields := []proxy.AppMCPField{{Name: "id", Type: "uuid", Readable: true}, {Name: "title", Type: "text", Readable: true, Writable: true}}
	m.MCPApp.Models = append(m.MCPApp.Models,
		proxy.AppMCPModel{Model: "Post", Schema: "public", Table: "post", Operations: []string{"read", "update", "publish"}, Key: []string{"id"}, Fields: fields, Versions: true},
		proxy.AppMCPModel{Model: "Page", Schema: "public", Table: "page", Operations: []string{"read", "update"}, Key: []string{"id"}, Fields: fields, Versions: true},
		proxy.AppMCPModel{Model: "Memo", Schema: "public", Table: "memo", Operations: []string{"read", "publish"}, Key: []string{"id"}, Fields: fields},
	)
	return m
}

func publishCall(body string) restCall {
	return restCall{
		method: http.MethodPost, target: "/rest/v1/rpc/publish", body: body,
		header: map[string]string{"Content-Profile": "supatype"},
	}
}

func TestAppMCPPublishIsAdmittedForAnExposedVersionedModel(t *testing.T) {
	bodies := []string{
		`{"model_table":"post","record_id":"p1"}`,
		`{"model_table":"post","record_id":"p1","version":3,"locales":["en","fr"]}`,
		`{"model_table":"post","record_id":"p1","version":null,"locales":null}`,
	}
	for _, body := range bodies {
		a := newAppRig(t, publishManifest())
		c := publishCall(body)
		code, _, got := c.send(t, a, c.token(t))
		hit, ok := a.lastHit()
		if code != http.StatusOK || !ok || hit.upstream != "postgrest" || hit.path != "/rpc/publish" {
			t.Errorf("%s: status %d %v, reached %v %s", body, code, got, ok, hit.path)
			continue
		}
		if hit.header.Get("Content-Profile") != "supatype" {
			t.Errorf("%s: Content-Profile %q", body, hit.header.Get("Content-Profile"))
		}
		if hit.header.Get("Content-Length") != strconv.Itoa(len(body)) {
			t.Errorf("%s: Content-Length %q, want the body the check read to be sent on", body, hit.header.Get("Content-Length"))
		}
	}
}

func TestAppMCPPublishIsRefusedWhenTheModelDoesNotOfferIt(t *testing.T) {
	cases := map[string]struct {
		body   string
		mutate func(*proxy.RouteManifest)
	}{
		"a model that is not exposed":         {`{"model_table":"secret","record_id":"p1"}`, nil},
		"an exposed model with no publish":    {`{"model_table":"page","record_id":"p1"}`, nil},
		"publish on a model with no versions": {`{"model_table":"memo","record_id":"p1"}`, nil},
		"a model switched off at runtime": {`{"model_table":"post","record_id":"p1"}`, func(m *proxy.RouteManifest) {
			m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"Post": {All: true}}
		}},
		"publish switched off at runtime": {`{"model_table":"post","record_id":"p1"}`, func(m *proxy.RouteManifest) {
			m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"Post": {Operations: []string{"publish"}}}
		}},
		"the project switched off at runtime": {`{"model_table":"post","record_id":"p1"}`, func(m *proxy.RouteManifest) {
			m.MCPApp.DisabledOperations = map[string]proxy.DisabledOps{"*": {All: true}}
		}},
		"a model whose name is not its table":    {`{"model_table":"Post","record_id":"p1"}`, nil},
		"a table that is a read-only model":      {`{"model_table":"note","record_id":"p1"}`, nil},
		"a model that exists in another schema":  {`{"model_table":"private.post","record_id":"p1"}`, nil},
		"a different key naming the model table": {`{"table":"post","record_id":"p1"}`, nil},
	}
	for name, c := range cases {
		m := publishManifest()
		if c.mutate != nil {
			c.mutate(m)
		}
		a := newAppRig(t, m)
		call := publishCall(c.body)
		code, _, body := call.send(t, a, call.token(t))
		if code/100 != 4 || code == http.StatusUnauthorized {
			t.Errorf("%s: status %d %v, want a 4xx refusal", name, code, body)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", name)
		}
	}
}

func TestAppMCPPublishNeedsTheWriteScope(t *testing.T) {
	for _, scope := range []string{"mcp:read", "none-of-ours"} {
		a := newAppRig(t, publishManifest())
		call := publishCall(`{"model_table":"post","record_id":"p1"}`)
		call.scope = scope
		code, header, body := call.send(t, a, call.token(t))
		if code != http.StatusForbidden || body["error"] != "insufficient_scope" {
			t.Errorf("%s: status %d %v, want 403 insufficient_scope", scope, code, body)
		}
		if got := header.Get("WWW-Authenticate"); got != `Bearer error="insufficient_scope", scope="mcp:write"` {
			t.Errorf("%s: WWW-Authenticate %q", scope, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", scope)
		}
	}
}

func TestAppMCPEveryOtherRpcStaysRefused(t *testing.T) {
	body := `{"model_table":"post","record_id":"p1"}`
	targets := []string{
		"/rest/v1/rpc/unpublish", "/rest/v1/rpc/create_drafts", "/rest/v1/rpc/restore_version", "/rest/v1/rpc/schedule",
		"/rest/v1/rpc/publish_all", "/rest/v1/rpc/Publish", "/rest/v1/rpc/publish/", "/rest/v1/rpc/publish/extra",
		"/rest/v1/rpc/publis%68", "/rest/v1/rpc/", "/rest/v1/rpc",
	}
	for _, target := range targets {
		a := newAppRig(t, publishManifest())
		call := publishCall(body)
		call.target = target
		code, _, got := call.send(t, a, call.token(t))
		if code != http.StatusForbidden || got["error"] != "not_exposed" {
			t.Errorf("%s: status %d %v, want 403 not_exposed", target, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", target)
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		a := newAppRig(t, publishManifest())
		call := publishCall(body)
		call.method = method
		code, _, got := call.send(t, a, call.token(t))
		if code != http.StatusForbidden || got["error"] != "not_exposed" {
			t.Errorf("%s publish: status %d %v, want 403 not_exposed", method, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s publish: reached the data API", method)
		}
	}
}

func TestAppMCPPublishNeedsTheSupatypeProfile(t *testing.T) {
	for name, profile := range map[string]string{"none": "", "public": "public", "another schema": "private", "different case": "Supatype", "padded": " supatype x"} {
		a := newAppRig(t, publishManifest())
		call := publishCall(`{"model_table":"post","record_id":"p1"}`)
		call.header = map[string]string{}
		if profile != "" {
			call.header["Content-Profile"] = profile
		}
		code, _, got := call.send(t, a, call.token(t))
		if code != http.StatusBadRequest || got["error"] != "not_exposed" {
			t.Errorf("%s: status %d %v, want 400 not_exposed", name, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", name)
		}
	}
}

func TestAppMCPPublishRefusesAnythingBeyondItsArguments(t *testing.T) {
	cases := map[string]restCall{
		"a body that is not JSON":                publishCall(`model_table=post`),
		"an empty body":                          publishCall(``),
		"a list":                                 publishCall(`[{"model_table":"post","record_id":"p1"}]`),
		"a model_table that is not text":         publishCall(`{"model_table":5,"record_id":"p1"}`),
		"no record":                              publishCall(`{"model_table":"post"}`),
		"a record that is not text":              publishCall(`{"model_table":"post","record_id":7}`),
		"a version that is not a number":         publishCall(`{"model_table":"post","record_id":"p1","version":"3"}`),
		"locales that are not a list":            publishCall(`{"model_table":"post","record_id":"p1","locales":"en"}`),
		"an argument the function does not have": publishCall(`{"model_table":"post","record_id":"p1","extra":1}`),
		"a query string":                         publishCall(`{"model_table":"post","record_id":"p1"}`).with(func(c *restCall) { c.target += "?select=id" }),
		"a plan request": publishCall(`{"model_table":"post","record_id":"p1"}`).with(func(c *restCall) {
			c.header["Accept"] = "application/vnd.pgrst.plan+json"
		}),
	}
	for name, call := range cases {
		a := newAppRig(t, publishManifest())
		code, _, got := call.send(t, a, call.token(t))
		if code != http.StatusBadRequest {
			t.Errorf("%s: status %d %v, want 400", name, code, got)
		}
		if _, ok := a.lastHit(); ok {
			t.Errorf("%s: reached the data API", name)
		}
	}
}

// A model that is exposed with publish is still reached only through its own table's routes for
// everything else: opening publish does not open the rpc namespace.
func TestAppMCPPublishDoesNotOpenTheRestOfTheModel(t *testing.T) {
	a := newAppRig(t, publishManifest())
	call := restCall{method: http.MethodPost, target: "/rest/v1/post", body: `{"title":"x"}`}
	code, _, got := call.send(t, a, call.token(t))
	if code != http.StatusForbidden || got["error"] != "not_exposed" {
		t.Errorf("a create on a model with no create: status %d %v, want 403 not_exposed", code, got)
	}
}
