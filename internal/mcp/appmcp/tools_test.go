package appmcp

import (
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

type args = map[string]any

func names(tools map[string]*sdk.Tool) []string {
	out := make([]string, 0, len(tools))
	for n := range tools {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func TestToolsAreGeneratedPerModelAndOperation(t *testing.T) {
	r := newRig(t, nil)
	got := names(toolNames(t, r.connect(t, token(t, "u1", nil))))
	want := []string{
		"note_get", "note_list", // no tool_prefix: the table name
		"page_delete", "page_get", "page_list", "page_publish",
		"task_create", "task_delete", "task_get", "task_list", "task_update",
		"whoami",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
}

func TestAnnotationsFollowTheOperation(t *testing.T) {
	r := newRig(t, nil)
	tools := toolNames(t, r.connect(t, token(t, "u1", nil)))
	for _, n := range []string{"task_list", "task_get", "whoami"} {
		if !tools[n].Annotations.ReadOnlyHint {
			t.Errorf("%s must be readOnly", n)
		}
	}
	if !tools["task_update"].Annotations.IdempotentHint || tools["task_update"].Annotations.ReadOnlyHint {
		t.Errorf("task_update annotations = %+v, want idempotent and not read only", tools["task_update"].Annotations)
	}
	if d := tools["task_delete"].Annotations.DestructiveHint; d == nil || !*d {
		t.Errorf("task_delete must be destructive")
	}
	if d := tools["task_create"].Annotations.DestructiveHint; d == nil || *d {
		t.Errorf("task_create must say it is not destructive")
	}
}

func TestInputSchemasAreTypedFromTheFields(t *testing.T) {
	r := newRig(t, nil)
	tools := toolNames(t, r.connect(t, token(t, "u1", nil)))

	create := schemaOf(t, tools["task_create"])
	props := create["properties"].(map[string]any)
	if _, has := props["id"]; has {
		t.Error("a generated key is not writable, so it is not in the create input")
	}
	if title := props["title"].(map[string]any); title["type"] != "string" || title["description"] != "What needs doing" {
		t.Errorf("title = %v", title)
	}
	status := props["status"].(map[string]any)
	if got, _ := status["enum"].([]any); len(got) != 3 || got[0] != "open" {
		t.Errorf("status enum = %v", status["enum"])
	}
	if props["points"].(map[string]any)["type"] != "integer" {
		t.Errorf("points = %v, want integer", props["points"])
	}
	if req, _ := create["required"].([]any); len(req) != 1 || req[0] != "title" {
		t.Errorf("required = %v, want only title", create["required"])
	}
	if create["additionalProperties"] != false {
		t.Error("an unknown field must be refused by the schema")
	}
	if desc := tools["task_create"].Description; !strings.Contains(desc, "A to-do item that belongs to the signed-in user") {
		t.Errorf("description %q lacks the developer's text", desc)
	}

	list := schemaOf(t, tools["task_list"])["properties"].(map[string]any)
	limit := list["limit"].(map[string]any)
	if limit["minimum"] != float64(1) || limit["maximum"] != float64(100) {
		t.Errorf("limit = %v, want 1 to 100", limit)
	}
	if _, has := list["filter"].(map[string]any)["properties"].(map[string]any)["status"]; !has {
		t.Errorf("filter must name the model's fields: %v", list["filter"])
	}

	if req, _ := schemaOf(t, tools["task_get"])["required"].([]any); len(req) != 1 || req[0] != "id" {
		t.Errorf("get requires the key, got %v", req)
	}
	del := schemaOf(t, tools["task_delete"])
	if req, _ := del["required"].([]any); slices.Contains(req, any("confirm")) {
		t.Errorf("task_delete must keep confirm optional, so a client that can be asked is asked, got required %v", req)
	}
	if _, has := del["properties"].(map[string]any)["confirm"]; !has {
		t.Error("task_delete still offers confirm")
	}
	if _, has := schemaOf(t, tools["page_delete"])["properties"].(map[string]any)["confirm"]; has {
		t.Error("page has confirm_delete false, so its delete takes no confirm")
	}
}

func TestOnlyReadScopeShowsNoWriteTools(t *testing.T) {
	r := newRig(t, nil)
	r.gw.verifyBody = `{"sub":"u1","email":"u1@example.test","client_id":"client-1","scopes":["mcp:read"]}`
	cs := r.connect(t, token(t, "u1", func(c jwt.MapClaims) { c["scope"] = "mcp:read" }))
	got := names(toolNames(t, cs))
	want := []string{"note_get", "note_list", "page_get", "page_list", "task_get", "task_list", "whoami"}
	if !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	if res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "task_create", Arguments: args{"title": "x"}}); err == nil && !res.IsError {
		t.Fatal("a hidden write tool must not run")
	}
	if n := len(r.gw.seen("/rest/")); n != 0 {
		t.Fatalf("data calls = %d", n)
	}
}

func TestANoScopeTokenCountsAsReadOnly(t *testing.T) {
	r := newRig(t, nil)
	r.gw.verifyBody = `{"sub":"u1","email":"e","client_id":"c","scopes":[]}`
	got := names(toolNames(t, r.connect(t, token(t, "u1", nil))))
	if slices.Contains(got, "task_create") || !slices.Contains(got, "task_list") {
		t.Fatalf("tools = %v", got)
	}
}

func lastRest(t *testing.T, r *rig) gwRequest {
	t.Helper()
	reqs := r.gw.seen("/rest/v1/")
	if len(reqs) == 0 {
		t.Fatal("no data call reached the gateway")
	}
	return reqs[len(reqs)-1]
}

func query(t *testing.T, uri string) url.Values {
	t.Helper()
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

func TestListGoesToRestAsTheCallerWithTheProofAndAnExplicitSelect(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"1","title":"a"}]`
	r.gw.restHeader = map[string][]string{"Content-Range": {"0-0/7"}}
	tok := token(t, "u1", nil)
	cs := r.connect(t, tok)

	out := structured(t, call(t, cs, "task_list", args{
		"filter": args{"status": "eq.open", "points": "gte.3"}, "order": "points.desc", "limit": 5, "offset": 10,
	}))
	req := lastRest(t, r)
	if !strings.HasPrefix(req.URI, "/rest/v1/task?") || req.Method != "GET" {
		t.Fatalf("request = %s %s", req.Method, req.URI)
	}
	if req.Auth != tok || !req.Proved {
		t.Errorf("the call must carry the caller's own bearer and a valid proof: auth match %v proved %v", req.Auth == tok, req.Proved)
	}
	q := query(t, req.URI)
	want := map[string]string{
		"select": "id,title,status,points", "status": "eq.open", "points": "gte.3", "order": "points.desc", "limit": "5", "offset": "10",
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("query %s = %q, want %q (%s)", k, q.Get(k), v, req.URI)
		}
	}
	if req.Header.Get("Prefer") != "count=exact" {
		t.Errorf("Prefer = %q", req.Header.Get("Prefer"))
	}
	if string(out["records"]) != `[{"id":"1","title":"a"}]` || string(out["count"]) != "7" {
		t.Errorf("output = %s", out)
	}
}

func TestListRefusesWhatCouldReachPastTheModel(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connect(t, token(t, "u1", nil))
	bad := map[string]args{
		"unknown filter column": {"filter": args{"owner_id": "eq.1"}},
		"reserved column":       {"filter": args{"select": "eq.1"}},
		"unlisted operator":     {"filter": args{"status": "not.eq.open"}},
		"no operator":           {"filter": args{"status": "open"}},
		"unknown order":         {"order": "owner_id.asc"},
		"limit over 100":        {"limit": 101},
		"limit zero":            {"limit": 0},
		"negative offset":       {"offset": -1},
		"unknown argument":      {"select": "*"},
	}
	for name, a := range bad {
		res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "task_list", Arguments: a})
		if err == nil && !res.IsError {
			t.Errorf("%s: must be refused", name)
		}
	}
	if n := len(r.gw.seen("/rest/")); n != 0 {
		t.Errorf("a refused request must not reach the gateway: %d calls", n)
	}
}

func TestGetSelectsOneRecordByKey(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"abc","title":"a"}]`
	cs := r.connect(t, token(t, "u1", nil))
	out := structured(t, call(t, cs, "task_get", args{"id": "abc"}))
	req := lastRest(t, r)
	if q := query(t, req.URI); q.Get("id") != "eq.abc" || q.Get("select") != "id,title,status,points" || req.Method != "GET" {
		t.Errorf("request = %s %s", req.Method, req.URI)
	}
	if string(out["record"]) != `{"id":"abc","title":"a"}` {
		t.Errorf("record = %s", out["record"])
	}
	r.gw.restBody = `[]`
	if res := call(t, cs, "task_get", args{"id": "nope"}); !res.IsError || !strings.Contains(textOf(res), "no record") {
		t.Errorf("a missing (or hidden) record is a tool error: %s", textOf(res))
	}
}

func TestCreateWritesOnlyWhatWasGivenAndReturnsTheRow(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restStatus = 201
	r.gw.restBody = `[{"id":"n1","title":"x","status":"open","points":null}]`
	cs := r.connect(t, token(t, "u1", nil))
	out := structured(t, call(t, cs, "task_create", args{"title": "x", "status": "open"}))
	req := lastRest(t, r)
	if req.Method != "POST" || !strings.HasPrefix(req.URI, "/rest/v1/task?") || req.Body != `{"status":"open","title":"x"}` {
		t.Errorf("request = %s %s body %s", req.Method, req.URI, req.Body)
	}
	if req.Header.Get("Prefer") != "return=representation" || query(t, req.URI).Get("select") != "id,title,status,points" {
		t.Errorf("Prefer %q uri %s", req.Header.Get("Prefer"), req.URI)
	}
	if !strings.Contains(string(out["record"]), `"n1"`) {
		t.Errorf("record = %s", out["record"])
	}
}

func TestWritesRefuseUnwritableMissingAndOutOfEnumFields(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connect(t, token(t, "u1", nil))
	bad := map[string]args{
		"generated key":    {"title": "x", "id": "5"},
		"unknown field":    {"title": "x", "owner_id": "5"},
		"missing required": {"status": "open"},
		"outside the enum": {"title": "x", "status": "deleted"},
	}
	for name, a := range bad {
		res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "task_create", Arguments: a})
		if err == nil && !res.IsError {
			t.Errorf("create %s: must be refused", name)
		}
	}
	for name, a := range map[string]args{
		"no field":      {"id": "1"},
		"writing a key": {"id": "1", "title": "x", "points": "many", "owner_id": "2"},
	} {
		res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "task_update", Arguments: a})
		if err == nil && !res.IsError {
			t.Errorf("update %s: must be refused", name)
		}
	}
	if n := len(r.gw.seen("/rest/")); n != 0 {
		t.Errorf("refused writes must not reach the gateway: %d calls", n)
	}
}

func TestUpdatePatchesOneRecordByKey(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"n1","title":"x","status":"done","points":null}]`
	cs := r.connect(t, token(t, "u1", nil))
	structured(t, call(t, cs, "task_update", args{"id": "n1", "status": "done"}))
	req := lastRest(t, r)
	if req.Method != "PATCH" || query(t, req.URI).Get("id") != "eq.n1" || req.Body != `{"status":"done"}` {
		t.Errorf("request = %s %s body %s", req.Method, req.URI, req.Body)
	}
	r.gw.restBody = `[]`
	if res := call(t, cs, "task_update", args{"id": "other", "status": "done"}); !res.IsError {
		t.Error("updating no row (hidden by the access rules) is an error, not success")
	}
}

func TestDeleteNeedsConfirmUnlessTheModelSaysOtherwise(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"n1"}]`
	cs := r.connect(t, token(t, "u1", nil))

	for _, a := range []args{{"id": "n1"}, {"id": "n1", "confirm": false}} {
		res, err := cs.CallTool(t.Context(), &sdk.CallToolParams{Name: "task_delete", Arguments: a})
		if err == nil && !res.IsError {
			t.Errorf("delete with %v must be refused", a)
		}
	}
	if n := len(r.gw.seen("/rest/")); n != 0 {
		t.Fatalf("an unconfirmed delete reached the gateway: %d", n)
	}
	structured(t, call(t, cs, "task_delete", args{"id": "n1", "confirm": true}))
	if req := lastRest(t, r); req.Method != "DELETE" || query(t, req.URI).Get("id") != "eq.n1" {
		t.Errorf("request = %s %s", req.Method, req.URI)
	}
	structured(t, call(t, cs, "page_delete", args{"id": "p1"}))
	if req := lastRest(t, r); req.Method != "DELETE" || !strings.HasPrefix(req.URI, "/rest/v1/page?") {
		t.Errorf("request = %s %s", req.Method, req.URI)
	}
}

func TestPublishCallsThePublishFunction(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `null`
	cs := r.connect(t, token(t, "u1", nil))
	structured(t, call(t, cs, "page_publish", args{"id": "p1", "locales": []string{"en"}}))
	req := lastRest(t, r)
	if req.Method != "POST" || !strings.HasPrefix(req.URI, "/rest/v1/rpc/publish") {
		t.Fatalf("request = %s %s", req.Method, req.URI)
	}
	if req.Header.Get("Content-Profile") != "supatype" || req.Body != `{"model_table":"page","record_id":"p1","locales":["en"]}` {
		t.Errorf("profile %q body %s", req.Header.Get("Content-Profile"), req.Body)
	}
}

func TestGatewayRefusalsReachTheAgentAsReadableToolErrors(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connect(t, token(t, "u1", nil))

	r.gw.restStatus, r.gw.restBody = 403, `{"error":"not_exposed"}`
	if res := call(t, cs, "task_list", nil); !res.IsError || !strings.Contains(textOf(res), "not_exposed") {
		t.Errorf("not exposed: %v %q", res.IsError, textOf(res))
	}
	r.gw.restHeader = map[string][]string{"Www-Authenticate": {`Bearer error="insufficient_scope", scope="mcp:write"`}}
	if res := call(t, cs, "task_create", args{"title": "x"}); !res.IsError || !strings.Contains(textOf(res), "mcp:write") {
		t.Errorf("insufficient scope: %v %q", res.IsError, textOf(res))
	}
}

func TestWhoamiAnswersFromTheVerifiedCaller(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connect(t, token(t, "u1", nil))
	out := structured(t, call(t, cs, "whoami", nil))
	if string(out["id"]) != `"u1"` || string(out["email"]) != `"u1@example.test"` || string(out["client_id"]) != `"client-1"` {
		t.Errorf("whoami = %s", out)
	}
	if n := len(r.gw.seen("/rest/")); n != 0 {
		t.Errorf("whoami needs no data call: %d", n)
	}
}

func TestEachModelIsAResource(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connect(t, token(t, "u1", nil))
	list, err := cs.ListResources(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var uris []string
	for _, res := range list.Resources {
		uris = append(uris, res.URI)
	}
	sort.Strings(uris)
	if strings.Join(uris, " ") != "supatype://models/Note supatype://models/Page supatype://models/Task" {
		t.Fatalf("resources = %v", uris)
	}
	read, err := cs.ReadResource(t.Context(), &sdk.ReadResourceParams{URI: "supatype://models/Task"})
	if err != nil {
		t.Fatal(err)
	}
	text := read.Contents[0].Text
	for _, want := range []string{`"title"`, `"task_list"`, `What needs doing`} {
		if !strings.Contains(text, want) {
			t.Errorf("resource %s lacks %s", text, want)
		}
	}
	if strings.Contains(text, "owner_id") {
		t.Error("an unexposed field leaked into the resource")
	}
}

func TestInitializeCarriesTheDevelopersInstructions(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connect(t, token(t, "u1", nil))
	init := cs.InitializeResult()
	if !strings.Contains(init.Instructions, "Manage the signed-in user tasks.") || init.ServerInfo.Title != "Acme Tasks" {
		t.Errorf("instructions %q title %q", init.Instructions, init.ServerInfo.Title)
	}
}

func TestDataCallsCarryTheKongTenantHeadersAndTheHeaderTenancyGateway(t *testing.T) {
	r := newRig(t, func(d *Deps) {
		d.Tenancy = mcpserver.HeaderTenancy{OriginTemplate: "https://{tenant}.example.test", GatewayTemplate: d.Tenancy.(mcpserver.FixedTenancy).Gateway}
	})
	r.kong = http.Header{"X-Supatype-Tenant": {"proj1"}, "X-Supatype-Tenant-Sig": {"sig-from-kong"}}
	structured(t, call(t, r.connect(t, token(t, "u1", nil)), "task_list", nil))
	req := lastRest(t, r)
	if req.Header.Get("X-Supatype-Tenant") != "proj1" || req.Header.Get("X-Supatype-Tenant-Sig") != "sig-from-kong" {
		t.Errorf("tenant headers on the data call = %v", req.Header)
	}
}

func TestGatewayRefusalCodesBecomeClearToolErrors(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connect(t, token(t, "u1", nil))
	cases := []struct {
		status        int
		body, wantAll string
	}{
		{400, `{"error":"not_exposed","column":"owner_id"}`, "owner_id"},
		{403, `{"error":"not_exposed"}`, "not exposed"},
		{400, `{"error":"invalid_body"}`, "request body"},
		{400, `{"error":"invalid_query"}`, "query"},
		{503, `{"error":"session_unavailable"}`, "try again"},
	}
	for _, c := range cases {
		r.gw.restStatus, r.gw.restBody = c.status, c.body
		res := call(t, cs, "task_list", nil)
		if !res.IsError || !strings.Contains(textOf(res), c.wantAll) {
			t.Errorf("%s: %v %q, want it to say %q", c.body, res.IsError, textOf(res), c.wantAll)
		}
	}
}
