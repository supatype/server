package platformmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const builderToolPath = "/internal/mcp/builder/tools/"

// newBuilderRig is a rig of a deployment that includes the app builder.
func newBuilderRig(t *testing.T) *rig {
	t.Helper()
	return newRig(t, 0, func(d *Deps) { d.Builder = true })
}

func builderSession(more map[string]any) map[string]any {
	args := map[string]any{"project": "shop", "session": "s-1"}
	for k, v := range more {
		args[k] = v
	}
	return args
}

func builderEnv(more map[string]any) map[string]any {
	args := map[string]any{"project": "shop", "environment": "staging"}
	for k, v := range more {
		args[k] = v
	}
	return args
}

const (
	onSession = `"project":"shop","session":"s-1"`
	onStaging = `"project":"shop","environment":"staging"`
)

var builderRouteCases = []struct {
	tool string
	args map[string]any
	body string
}{
	{"start_build", builderEnv(map[string]any{"target": "web", "title": "Shop"}), `{` + onStaging + `,"input":{"target":"web","title":"Shop"}}`},
	{"list_files", builderSession(nil), `{` + onSession + `,"input":{}}`},
	{"read_file", builderSession(map[string]any{"path": "src/a.ts"}), `{` + onSession + `,"input":{"path":"src/a.ts"}}`},
	{"search_files", builderSession(map[string]any{"query": "Card", "glob": "src/**"}), `{` + onSession + `,"input":{"query":"Card","glob":"src/**"}}`},
	{"write_file", builderSession(map[string]any{"path": "a.ts", "content": "<a>"}), `{` + onSession + `,"input":{"path":"a.ts","content":"<a>"}}`},
	{"edit_file", builderSession(map[string]any{"path": "a.ts", "old_text": "x", "new_text": ""}), `{` + onSession + `,"input":{"path":"a.ts","oldText":"x","newText":""}}`},
	{"start_check", builderSession(map[string]any{"kind": "build"}), `{` + onSession + `,"input":{"kind":"build"}}`},
	{"get_check", builderSession(map[string]any{"check_id": "c1"}), `{` + onSession + `,"input":{"checkId":"c1"}}`},
	{"get_preview_logs", builderSession(map[string]any{"lines": 20}), `{` + onSession + `,"input":{"lines":20}}`},
	{"checkpoint", builderSession(map[string]any{"label": "before"}), `{` + onSession + `,"input":{"label":"before"}}`},
	{"plan_publish", builderSession(nil), `{` + onSession + `,"input":{}}`},
	{"set_schedules", builderEnv(map[string]any{"schedules": map[string]any{}}), `{` + onStaging + `,"input":{"schedules":{}}}`},
	{"set_rebuild_target", builderEnv(map[string]any{"enabled": false}), `{` + onStaging + `,"input":{"enabled":false}}`},
	// An empty value removes a setting, so it is sent; a key that was not given is not.
	{"set_studio_settings", builderEnv(map[string]any{"patterns": []any{}}), `{` + onStaging + `,"input":{"patterns":[]}}`},
	{"list_capabilities", map[string]any{"project": "shop"}, `{"project":"shop","input":{}}`},
	{"get_recipe", map[string]any{"project": "shop", "key": "blog"}, `{"project":"shop","input":{"key":"blog"}}`},
	{"search_docs", map[string]any{"project": "shop", "query": "rls"}, `{"project":"shop","input":{"query":"rls"}}`},
	{"request_capability", map[string]any{"project": "shop", "capability": "sms", "description": "texts"}, `{"project":"shop","input":{"capability":"sms","description":"texts"}}`},
}

func TestEveryBuilderToolCallsItsRouteWithWhatItWasGiven(t *testing.T) {
	covered := []string{}
	for _, c := range builderRouteCases {
		covered = append(covered, c.tool)
		t.Run(c.tool, func(t *testing.T) {
			r := newBuilderRig(t)
			r.cp.reply(http.StatusOK, `{"data":{"ok":true}}`)
			res := callTool(t, r.connect(t, mint(t, deployClaims())), c.tool, c.args)
			if res.IsError {
				t.Fatalf("tool failed: %s", textOf(res))
			}
			got := r.cp.only(t)
			if got.method != http.MethodPost || got.uri != builderToolPath+c.tool || got.body != c.body {
				t.Errorf("sent %s %s %s\nwant POST %s %s", got.method, got.uri, got.body, builderToolPath+c.tool, c.body)
			}
			if got.proof == "" || got.auth == "" {
				t.Error("the call carries no proof or no token")
			}
		})
	}
	for _, tool := range builderTools() {
		if !slices.Contains(covered, tool.name) {
			t.Errorf("%s has no route case", tool.name)
		}
	}
}

func TestABuilderCallWithABadArgumentIsNotSent(t *testing.T) {
	cases := []struct {
		name, tool string
		args       map[string]any
		want       string
	}{
		{"a project that is a path", "read_file", map[string]any{"project": "../x", "session": "s-1", "path": "a"}, "project is required"},
		{"a session that is a path", "read_file", map[string]any{"project": "shop", "session": "a/b", "path": "a"}, "session is required"},
		{"no path", "read_file", builderSession(map[string]any{"path": " "}), "path is required"},
		{"nothing to replace", "edit_file", builderSession(map[string]any{"path": "a", "old_text": "", "new_text": "b"}), "old_text is required"},
		{"an unknown check", "start_check", builderSession(map[string]any{"kind": "deploy"}), "kind must be"},
		{"a null schedule map, which would clear every job", "set_schedules", builderEnv(map[string]any{"schedules": nil}), "schedules"},
		{"no studio setting", "set_studio_settings", builderEnv(nil), "send livePreview, patterns or both"},
		{"negative lines", "get_preview_logs", builderSession(map[string]any{"lines": -1}), "lines must be"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newBuilderRig(t)
			res, err := r.connect(t, mint(t, deployClaims())).CallTool(context.Background(), &sdk.CallToolParams{Name: c.tool, Arguments: c.args})
			said := ""
			if err != nil {
				said = err.Error()
			} else if res.IsError {
				said = textOf(res)
			}
			if !strings.Contains(said, c.want) {
				t.Errorf("answered %q, want it to contain %q", said, c.want)
			}
			if n := len(r.cp.requests()); n != 0 {
				t.Errorf("%d control plane calls, want none", n)
			}
		})
	}
}

func TestBuilderToolsAreListedOnlyToAGrantThatDeploys(t *testing.T) {
	for _, c := range []struct {
		name  string
		token string
		want  bool
	}{{"deploy", mint(t, deployClaims()), true}, {"write", mint(t, writeClaims()), false}, {"opaque", opaqueSample, false}} {
		listed := toolNamesOf(t, newBuilderRig(t).connect(t, c.token))
		for _, tool := range builderTools() {
			if _, got := listed[tool.name]; got != c.want {
				t.Errorf("%s: %s listed = %v, want %v", c.name, tool.name, got, c.want)
			}
		}
	}
}

func TestNoBuilderToolCanApproveOrTouchASecret(t *testing.T) {
	for _, tool := range builderTools() {
		if strings.Contains(tool.name, "approv") || strings.Contains(tool.name, "secret") {
			t.Errorf("%s is offered to outside clients", tool.name)
		}
		if tool.title == "" || tool.description == "" {
			t.Errorf("%s has no title or description", tool.name)
		}
	}
}

func TestStartBuildOffersOnlyTheThreeTargets(t *testing.T) {
	listed := toolNamesOf(t, newBuilderRig(t).connect(t, mint(t, deployClaims())))
	raw, _ := json.Marshal(listed["start_build"].InputSchema)
	for _, want := range []string{`"enum":["web","brochure","mobile"]`, `"enum":["production","staging","preview"]`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("start_build's schema has no %s: %s", want, raw)
		}
	}
}

func TestAPublishThatWaitsForAPersonNamesTheToolThatAppliesIt(t *testing.T) {
	r := newBuilderRig(t)
	r.cp.reply(http.StatusOK, `{"data":{"status":"needs_approval","plan":{"id":"p1","approvalUrl":"https://app.example.test/p1"}}}`)
	cs := r.connect(t, mint(t, deployClaims()))
	if described := toolNamesOf(t, cs)["plan_publish"].Description; !strings.Contains(described, "apply_site_source_plan") {
		t.Errorf("plan_publish does not say how an approved plan is applied: %q", described)
	}
	res := callTool(t, cs, "plan_publish", builderSession(nil))
	if res.IsError || !strings.Contains(textOf(res), "https://app.example.test/p1") {
		t.Errorf("answered %q", textOf(res))
	}
}

func TestABuilderRefusalSaysWhatToDoNext(t *testing.T) {
	for code, advice := range builderAdvice {
		r := newBuilderRig(t)
		r.cp.reply(http.StatusNotFound, `{"error":"`+code+`","message":"No."}`)
		res := callTool(t, r.connect(t, mint(t, deployClaims())), "list_files", builderSession(nil))
		if !res.IsError || !strings.Contains(textOf(res), advice) {
			t.Errorf("%s answered %q", code, textOf(res))
		}
	}
}

func TestADeployGrantIsToldHowToBuildAndCanReadTheCatalog(t *testing.T) {
	r := newBuilderRig(t)
	cs := r.connect(t, mint(t, deployClaims()))
	if got := cs.InitializeResult().Instructions; !strings.Contains(got, "supatype://builder/capabilities") || !strings.Contains(got, "You cannot approve") {
		t.Errorf("instructions = %q", got)
	}
	r.cp.reply(http.StatusOK, `{"data":{"capabilities":[{"key":"blog"}]}}`)
	read, err := cs.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: "supatype://builder/capabilities"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(read.Contents) != 1 || read.Contents[0].Text != `{"capabilities":[{"key":"blog"}]}` {
		t.Errorf("contents = %+v", read.Contents)
	}
	got := r.cp.only(t)
	if got.method != http.MethodGet || got.uri != "/internal/mcp/builder/catalog" || got.proof == "" {
		t.Errorf("sent %s %s", got.method, got.uri)
	}
	last := r.audit.all()
	if len(last) != 1 || last[0].Tool != "supatype://builder/capabilities" || last[0].Sub != testSub {
		t.Errorf("audit = %+v", last)
	}
}

func TestACatalogReadTheControlPlaneRefusesIsAnError(t *testing.T) {
	r := newBuilderRig(t)
	cs := r.connect(t, mint(t, deployClaims()))
	r.cp.reply(http.StatusNotFound, `{"error":"builder_not_available","message":"Not on."}`)
	_, err := cs.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: "supatype://builder/capabilities"})
	if err == nil || !strings.Contains(err.Error(), "builder_not_available") {
		t.Errorf("err = %v", err)
	}
}

func TestAWriteGrantGetsNoInstructionsAndNoResources(t *testing.T) {
	cs := newBuilderRig(t).connect(t, mint(t, writeClaims()))
	init := cs.InitializeResult()
	if init.Instructions != "" || init.Capabilities.Resources != nil {
		t.Errorf("instructions %q, resources %+v", init.Instructions, init.Capabilities.Resources)
	}
}

// A deployment that does not include the builder shows none of it, even to a grant that deploys.
func TestWithoutTheBuilderNoneOfItIsShownOrAnswered(t *testing.T) {
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, deployClaims()))
	listed := toolNamesOf(t, cs)
	for _, tool := range builderTools() {
		if _, got := listed[tool.name]; got {
			t.Errorf("%s is listed", tool.name)
		}
	}
	init := cs.InitializeResult()
	if init.Instructions != "" || init.Capabilities.Resources != nil {
		t.Errorf("instructions %q, resources %+v", init.Instructions, init.Capabilities.Resources)
	}
	_, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "start_build", Arguments: builderEnv(map[string]any{"target": "web"})})
	if err == nil || !strings.Contains(err.Error(), `unknown tool "start_build"`) {
		t.Errorf("calling start_build: %v, want an unknown tool", err)
	}
	if _, err := cs.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: "supatype://builder/capabilities"}); err == nil {
		t.Error("the builder's catalog was read")
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}
