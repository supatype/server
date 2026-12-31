package platformmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	jwt "github.com/golang-jwt/jwt/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

func deployClaims() jwt.MapClaims {
	return with(claims(), "scope", "mcp:read mcp:write mcp:deploy org:o1")
}

var deployToolNames = []string{
	"get_schema_source", "list_migrations", "plan_schema_change", "apply_schema_plan",
	"get_function_source", "list_function_versions", "deploy_functions", "rollback_functions", "get_deploy_plan", "list_deploy_plans", "rollback_schema",
	"stage_site_files", "publish_site", "rollback_site",
	"get_project_settings", "update_project_setting",
	"stage_site_source", "rebuild_site", "get_site_source", "list_site_builds", "get_site_build", "apply_site_source_plan",
}

func toolNamesOf(t *testing.T, cs *sdk.ClientSession) map[string]*sdk.Tool {
	t.Helper()
	listed, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*sdk.Tool{}
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool
	}
	return byName
}

func TestDeployToolsAreListedOnlyToAGrantThatHoldsMcpDeploy(t *testing.T) {
	cases := []struct {
		name  string
		token func(*testing.T) string
		want  bool
		write bool
	}{
		{"read only", func(t *testing.T) string { return mint(t, claims()) }, false, false},
		{"read and write", func(t *testing.T) string { return mint(t, writeClaims()) }, false, true},
		{"deploy beside write", func(t *testing.T) string { return mint(t, deployClaims()) }, true, true},
		{"deploy without write", func(t *testing.T) string { return mint(t, with(claims(), "scope", "mcp:read mcp:deploy org:o1")) }, false, false},
		{"opaque token", func(*testing.T) string { return opaqueSample }, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, 0)
			listed := toolNamesOf(t, r.connect(t, c.token(t)))
			for _, name := range deployToolNames {
				if _, got := listed[name]; got != c.want {
					t.Errorf("%s listed = %v, want %v", name, got, c.want)
				}
			}
			if _, ok := listed["create_record"]; ok != c.write {
				t.Errorf("create_record listed = %v for %s", ok, c.name)
			}
		})
	}
}

func TestAWriteGrantCallingADeployToolItIsNotShownIsRefused(t *testing.T) {
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, writeClaims()))
	if res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "apply_schema_plan", Arguments: map[string]any{"project": "shop", "environment": "staging", "plan": "p1"}}); err == nil && !res.IsError {
		t.Errorf("a write grant called apply_schema_plan: %s", textOf(res))
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}

func TestEveryDeployToolHasATitleAndTheRightHints(t *testing.T) {
	r := newRig(t, 0)
	listed := toolNamesOf(t, r.connect(t, mint(t, deployClaims())))
	reads := map[string]bool{"get_schema_source": true, "list_migrations": true, "get_function_source": true, "list_function_versions": true, "get_deploy_plan": true, "list_deploy_plans": true, "get_project_settings": true, "get_site_source": true, "list_site_builds": true, "get_site_build": true}
	destructive := map[string]bool{"apply_schema_plan": true, "deploy_functions": true, "rollback_functions": true, "rollback_schema": true, "publish_site": true, "rollback_site": true, "apply_site_source_plan": true, "update_project_setting": true}
	for _, name := range deployToolNames {
		tool := listed[name]
		if tool == nil || tool.Title == "" || tool.Annotations == nil || tool.Annotations.Title != tool.Title {
			t.Errorf("%s: missing or untitled: %+v", name, tool)
			continue
		}
		a := tool.Annotations
		if a.ReadOnlyHint != reads[name] {
			t.Errorf("%s readOnlyHint = %v", name, a.ReadOnlyHint)
		}
		if !reads[name] && (a.DestructiveHint == nil || *a.DestructiveHint != destructive[name]) {
			t.Errorf("%s destructiveHint = %v, want %v", name, a.DestructiveHint, destructive[name])
		}
		if a.DestructiveHint == nil || a.OpenWorldHint == nil {
			t.Errorf("%s must give explicit destructiveHint and openWorldHint booleans", name)
		} else if reads[name] && *a.DestructiveHint {
			t.Errorf("%s is a read and says destructiveHint true", name)
		} else if a.OpenWorldHint != nil && *a.OpenWorldHint {
			t.Errorf("%s openWorldHint = true, want false", name)
		}
	}
}

func TestEveryDeployToolRequiresAProjectAndAnEnvironmentOfThreeAndHasNoDefault(t *testing.T) {
	r := newRig(t, 0)
	for name, tool := range toolNamesOf(t, r.connect(t, mint(t, deployClaims()))) {
		if !contains(deployToolNames, name) {
			continue
		}
		raw, _ := json.Marshal(tool.InputSchema)
		var s struct {
			Required   []string `json:"required"`
			Properties map[string]struct {
				Enum    []string `json:"enum"`
				Default any      `json:"default"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		if !contains(s.Required, "project") || !contains(s.Required, "environment") {
			t.Errorf("%s requires %v", name, s.Required)
		}
		env := s.Properties["environment"]
		if strings.Join(env.Enum, ",") != "production,staging,preview" || env.Default != nil {
			t.Errorf("%s environment = %+v", name, env)
		}
	}
}

func TestEveryPlatformToolParameterHasAType(t *testing.T) {
	r := newRig(t, 0)
	for name, tool := range toolNamesOf(t, r.connect(t, mint(t, deployClaims()))) {
		raw, _ := json.Marshal(tool.InputSchema)
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		checkParameterTypes(t, name, "", schema)
	}
}

func checkParameterTypes(t *testing.T, tool, path string, schema map[string]any) {
	t.Helper()
	if props, ok := schema["properties"].(map[string]any); ok {
		for name, raw := range props {
			prop, ok := raw.(map[string]any)
			if !ok {
				t.Errorf("%s %s%s is not an object schema", tool, path, name)
				continue
			}
			if _, hasType := prop["type"]; !hasType {
				t.Errorf("%s %s%s has no type", tool, path, name)
			}
			checkParameterTypes(t, tool, path+name+".", prop)
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		checkParameterTypes(t, tool, path+"[].", items)
	}
	if defs, ok := schema["$defs"].(map[string]any); ok {
		for name, raw := range defs {
			if def, ok := raw.(map[string]any); ok {
				checkParameterTypes(t, tool, path+name+".", def)
			}
		}
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// routeCase is one deploy tool, what it is called with, and the one call it must make.
type routeCase struct {
	tool   string
	args   map[string]any
	method string
	uri    string
	body   string
}

const stagingDeploy = "/internal/mcp/deploy/shop/staging"

var routeCases = []routeCase{
	{"get_schema_source", map[string]any{}, "GET", stagingDeploy + "/schema/source", ""},
	{"list_migrations", map[string]any{}, "GET", stagingDeploy + "/schema/migrations", ""},
	{"plan_schema_change", map[string]any{"base": "20261201_init", "files": []map[string]any{{"path": "schema/a.ts", "content": "export {}"}}, "removed": []string{"schema/b.ts"}, "hooks": []map[string]any{{"name": "h", "source": "x"}}},
		"POST", stagingDeploy + "/schema/plan",
		`{"base":"20261201_init","files":[{"path":"schema/a.ts","content":"export {}"}],"removed":["schema/b.ts"],"hooks":[{"name":"h","source":"x"}]}`},
	{"apply_schema_plan", map[string]any{"plan": "p-1"}, "POST", stagingDeploy + "/schema/apply", `{"plan":"p-1"}`},
	{"get_function_source", map[string]any{"name": "hello", "version": "previous"}, "GET", stagingDeploy + "/functions/hello/source?version=previous", ""},
	{"get_function_source", map[string]any{"name": "hello", "version": "3"}, "GET", stagingDeploy + "/functions/hello/source?version=3", ""},
	{"list_function_versions", map[string]any{"name": "hello"}, "GET", stagingDeploy + "/functions/hello/versions", ""},
	{"rollback_functions", map[string]any{"name": "hello", "version": 2}, "POST", stagingDeploy + "/functions/rollback", `{"name":"hello","version":2}`},
	{"rollback_functions", map[string]any{"plan": "p-1"}, "POST", stagingDeploy + "/functions/rollback", `{"plan":"p-1"}`},
	{"deploy_functions", map[string]any{"functions": []map[string]any{{"name": "hello", "entrypoint": "index.ts", "source": "x"}}}, "POST", stagingDeploy + "/functions/deploy", `{"functions":[{"name":"hello","entrypoint":"index.ts","source":"x"}]}`},
	{"get_deploy_plan", map[string]any{"plan": "p-1"}, "GET", stagingDeploy + "/plans/p-1", ""},
	{"list_deploy_plans", map[string]any{}, "GET", stagingDeploy + "/plans", ""},
	{"list_deploy_plans", map[string]any{"kind": "schema", "limit": 5}, "GET", stagingDeploy + "/plans?kind=schema&limit=5", ""},
	{"plan_schema_change", map[string]any{"base": "20261201_init", "files": []map[string]any{{"path": "schema/a.ts", "content": "export {}"}}, "allow_destructive": true},
		"POST", stagingDeploy + "/schema/plan",
		`{"base":"20261201_init","files":[{"path":"schema/a.ts","content":"export {}"}],"allow_destructive":true}`},
	{"plan_schema_change", map[string]any{"base": "20261201_init", "files": []map[string]any{{"path": "schema/a.ts", "content": "export {}"}}, "renames": map[string]any{"version": 1, "renames": []map[string]any{{"id": "r1", "kind": "column", "table": "post", "from": "body", "to": "content", "declared_by": "Nic", "declared_at": "2026-12-15T00:00:00Z"}}}},
		"POST", stagingDeploy + "/schema/plan",
		`{"base":"20261201_init","files":[{"path":"schema/a.ts","content":"export {}"}],"renames":{"version":1,"renames":[{"id":"r1","kind":"column","table":"post","from":"body","to":"content","declared_by":"Nic","declared_at":"2026-12-15T00:00:00Z"}]}}`},
	{"rollback_schema", map[string]any{"allow_destructive": true}, "POST", stagingDeploy + "/schema/rollback", `{"allow_destructive":true}`},
	{"rollback_schema", map[string]any{"plan": "p-1"}, "POST", stagingDeploy + "/schema/rollback", `{"plan":"p-1"}`},
	{"stage_site_files", map[string]any{"base": "empty", "spa": true, "files": []map[string]any{{"path": "index.html", "content": "<p>hi</p>"}, {"path": "logo.png", "content": "iVBORw0=", "encoding": "base64"}}, "remove": []string{"old.html"}},
		"POST", stagingDeploy + "/site/stage",
		`{"base":"empty","files":[{"path":"index.html","content":"<p>hi</p>"},{"path":"logo.png","content":"iVBORw0=","encoding":"base64"}],"remove":["old.html"],"spa":true}`},
	{"publish_site", map[string]any{"draft": "d-1"}, "POST", stagingDeploy + "/site/publish", `{"draft":"d-1"}`},
	{"rollback_site", map[string]any{"to": "dep-1"}, "POST", stagingDeploy + "/site/rollback", `{"to":"dep-1"}`},
	{"rollback_site", map[string]any{}, "POST", stagingDeploy + "/site/rollback", `{}`},
	{"get_project_settings", map[string]any{}, "GET", stagingDeploy + "/settings", ""},
	{"update_project_setting", map[string]any{"section": "appMcp", "key": "enabled", "value": true}, "PUT", stagingDeploy + "/settings/appMcp/enabled", `{"value":true}`},
	{"update_project_setting", map[string]any{"section": "publishing", "key": "draftVisibility", "value": []string{"admin", "editor"}}, "PUT", stagingDeploy + "/settings/publishing/draftVisibility", `{"value":["admin","editor"]}`},
	{"update_project_setting", map[string]any{"section": "publishing", "key": "previewDefaultTtl", "value": 900}, "PUT", stagingDeploy + "/settings/publishing/previewDefaultTtl", `{"value":900}`},
	{"update_project_setting", map[string]any{"section": "realtime", "key": "recheckSeconds", "value": 300}, "PUT", stagingDeploy + "/settings/realtime/recheckSeconds", `{"value":300}`},
	{"update_project_setting", map[string]any{"section": "site", "key": "frameAncestors", "value": []string{"https://partner.example.com"}}, "PUT", stagingDeploy + "/settings/site/frameAncestors", `{"value":["https://partner.example.com"]}`},
	{"update_project_setting", map[string]any{"section": "appMcp", "key": "limits", "value": map[string]any{"perUserInFlight": 2}}, "PUT", stagingDeploy + "/settings/appMcp/limits", `{"value":{"perUserInFlight":2}}`},
	{"stage_site_source", map[string]any{"base": "empty", "files": []map[string]any{{"path": "index.astro", "content": "<h1>hi</h1>"}}, "remove": []string{"old.astro"}, "build": map[string]any{"framework": "astro", "packageManager": "pnpm", "buildCommand": "astro build", "outputDirectory": "dist", "spa": true}},
		"POST", stagingDeploy + "/site/source/stage",
		`{"base":"empty","files":[{"path":"index.astro","content":"<h1>hi</h1>"}],"remove":["old.astro"],"build":{"framework":"astro","packageManager":"pnpm","buildCommand":"astro build","outputDirectory":"dist","spa":true}}`},
	{"stage_site_source", map[string]any{}, "POST", stagingDeploy + "/site/source/stage", `{}`},
	{"rebuild_site", map[string]any{}, "POST", stagingDeploy + "/site/rebuild", `{}`},
	{"rebuild_site", map[string]any{"sourceSha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}, "POST", stagingDeploy + "/site/rebuild",
		`{"sourceSha256":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`},
	{"get_site_source", map[string]any{}, "GET", stagingDeploy + "/site/source", ""},
	{"get_site_source", map[string]any{"files": true}, "GET", stagingDeploy + "/site/source?files=true", ""},
	{"list_site_builds", map[string]any{}, "GET", stagingDeploy + "/site/builds", ""},
	{"list_site_builds", map[string]any{"limit": 5}, "GET", stagingDeploy + "/site/builds?limit=5", ""},
	{"get_site_build", map[string]any{"id": "build-1"}, "GET", stagingDeploy + "/site/builds/build-1", ""},
	{"apply_site_source_plan", map[string]any{"plan": "p-1"}, "POST", stagingDeploy + "/site/source/apply", `{"plan":"p-1"}`},
}

func (c routeCase) input() map[string]any {
	in := map[string]any{"project": "shop", "environment": "staging"}
	for k, v := range c.args {
		in[k] = v
	}
	return in
}

func TestEachDeployToolCallsItsRouteWithTheCallersTokenAndAProof(t *testing.T) {
	for _, c := range routeCases {
		t.Run(c.tool, func(t *testing.T) {
			r := newRig(t, 0)
			r.cp.reply(200, `{"data":{"status":"ok"}}`)
			token := mint(t, deployClaims())
			res := callTool(t, r.connect(t, token), c.tool, c.input())
			if res.IsError {
				t.Fatalf("%s: %s", c.tool, textOf(res))
			}
			got := r.cp.only(t)
			if got.method != c.method || got.uri != c.uri || got.auth != "Bearer "+token || got.proof == "" || got.cookie != "" {
				t.Errorf("call %+v, want %s %s as the caller with a proof and no cookie", got, c.method, c.uri)
			}
			sameJSON(t, got.body, c.body)
			if c.body != "" && got.contentType != "application/json" {
				t.Errorf("content type %q", got.contentType)
			}
		})
	}
}

func TestDeployToolsRefuseATargetThatIsNotPlainBeforeAnythingIsSent(t *testing.T) {
	bad := []map[string]any{
		{"project": "../x", "environment": "staging"},
		{"project": "a/b", "environment": "staging"},
		{"project": "a.b", "environment": "staging"},
		{"project": "shop%2f", "environment": "staging"},
		{"project": "", "environment": "staging"},
		{"project": "shop", "environment": ""},
		{"project": "shop"},
		{"project": "shop", "environment": "prod"},
		{"project": "shop", "environment": "staging/../production"},
		{"project": "shop", "environment": "Production"},
	}
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, deployClaims()))
	for _, in := range bad {
		for _, tool := range []string{"get_schema_source", "apply_schema_plan"} {
			args := map[string]any{"plan": "p-1"}
			for k, v := range in {
				args[k] = v
			}
			res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
			if err == nil && !res.IsError {
				t.Errorf("%s accepted %v: %s", tool, in, textOf(res))
			}
		}
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls for a bad target, want none", n)
	}
}

func TestDeployToolsRefuseAnIdThatCouldLeaveItsPathSegment(t *testing.T) {
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, deployClaims()))
	for _, c := range []routeCase{
		{"get_function_source", map[string]any{"name": "../../x"}, "", "", ""},
		{"get_function_source", map[string]any{"name": "hello", "version": "latest"}, "", "", ""},
		{"get_deploy_plan", map[string]any{"plan": "a/../b"}, "", "", ""},
		{"list_deploy_plans", map[string]any{"kind": "nonsense"}, "", "", ""},
		{"list_deploy_plans", map[string]any{"kind": "schema&limit=1"}, "", "", ""},
		{"list_deploy_plans", map[string]any{"limit": 51}, "", "", ""},
		{"list_deploy_plans", map[string]any{"limit": -1}, "", "", ""},
		{"apply_schema_plan", map[string]any{"plan": ""}, "", "", ""},
		{"get_function_source", map[string]any{"name": "hello", "version": "0"}, "", "", ""},
		{"get_function_source", map[string]any{"name": "hello", "version": "03"}, "", "", ""},
		{"get_function_source", map[string]any{"name": "hello", "version": "+3"}, "", "", ""},
		{"get_function_source", map[string]any{"name": "hello", "version": "1e3"}, "", "", ""},
		{"get_function_source", map[string]any{"name": "hello", "version": "-1"}, "", "", ""},
		{"list_function_versions", map[string]any{"name": "../x"}, "", "", ""},
		{"rollback_functions", map[string]any{}, "", "", ""},
		{"rollback_functions", map[string]any{"name": "hello"}, "", "", ""},
		{"rollback_functions", map[string]any{"version": 2}, "", "", ""},
		{"rollback_functions", map[string]any{"name": "hello", "version": 0}, "", "", ""},
		{"rollback_functions", map[string]any{"name": "hello", "version": -2}, "", "", ""},
		{"rollback_functions", map[string]any{"name": "hello", "version": 1000000000}, "", "", ""},
		{"rollback_functions", map[string]any{"name": "hello", "version": 9007199254740991}, "", "", ""},
		{"get_function_source", map[string]any{"name": "hello", "version": "1000000000"}, "", "", ""},
		{"rollback_functions", map[string]any{"name": "../x", "version": 2}, "", "", ""},
		{"rollback_functions", map[string]any{"name": "hello", "version": 2, "plan": "p-1"}, "", "", ""},
		{"rollback_functions", map[string]any{"plan": "a/../b"}, "", "", ""},
		{"deploy_functions", map[string]any{}, "", "", ""},
		{"deploy_functions", map[string]any{"plan": "p-1", "functions": []map[string]any{{"name": "f", "entrypoint": "i.ts", "source": "x"}}}, "", "", ""},
		{"plan_schema_change", map[string]any{"base": nil, "files": []map[string]any{}}, "", "", ""},
		{"rollback_schema", map[string]any{}, "", "", ""},
		{"rollback_schema", map[string]any{"allow_destructive": false}, "", "", ""},
		{"rollback_schema", map[string]any{"plan": "p-1", "allow_destructive": true}, "", "", ""},
		{"rollback_schema", map[string]any{"plan": "a/../b"}, "", "", ""},
	} {
		if res := callTool(t, cs, c.tool, c.input()); !res.IsError {
			t.Errorf("%s %v was accepted: %s", c.tool, c.args, textOf(res))
		}
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}

func TestAnApprovalRequiredAnswerIsANormalResultWithThePlanAndTheLink(t *testing.T) {
	for _, tool := range []string{"apply_schema_plan", "deploy_functions", "rollback_functions", "rollback_schema"} {
		t.Run(tool, func(t *testing.T) {
			r := newRig(t, 0)
			r.cp.reply(202, `{"error":"approval_required","plan":{"id":"p-9","needsApproval":true,"approvalUrl":"https://studio.example.test/project/st1/deploy-plans/p-9","expiresAt":"2026-12-10T12:30:00Z"}}`)
			args := map[string]any{"project": "shop", "environment": "production", "plan": "p-9"}
			res := callTool(t, r.connect(t, mint(t, deployClaims())), tool, args)
			text := textOf(res)
			if res.IsError {
				t.Fatalf("approval_required is not an error: %s", text)
			}
			for _, want := range []string{"approval_required", "https://studio.example.test/project/st1/deploy-plans/p-9", `call ` + tool + ` again with plan "p-9"`, `"id":"p-9"`} {
				if !strings.Contains(text, want) {
					t.Errorf("result lacks %q: %s", want, text)
				}
			}
			out := structured(t, res)
			if string(out["status"]) != `"approval_required"` || string(out["approvalUrl"]) != `"https://studio.example.test/project/st1/deploy-plans/p-9"` || string(out["planId"]) != `"p-9"` {
				t.Errorf("structured result %v", out)
			}
			if e := r.audit.all(); len(e) != 1 || e[0].Result != mcpserver.ResultOK || e[0].Tool != tool {
				t.Errorf("audit %+v", e)
			}
		})
	}
}

func TestEveryRefusalCodeOfTheContractReachesTheAgentWithItsMessage(t *testing.T) {
	statuses := map[string]int{
		"deploy_not_granted": 403, "no_deploy_role": 403, "destructive_refused": 422, "config_refused": 422, "compile_failed": 422,
		"nothing_to_roll_back": 409, "no_rollback_sql": 409, "engine_too_old": 409, "plan_is_rollback": 409, "plan_not_rollback": 409,
		"hooks_refused": 422, "base_moved": 409, "plan_applied": 409, "plan_expired": 410,
		"too_large": 413, "compile_busy": 429, "rate_limited": 429, "audit_unavailable": 503, "validation_error": 400,
	}
	for code, status := range statuses {
		t.Run(code, func(t *testing.T) {
			r := newRig(t, 0)
			r.cp.reply(status, `{"error":"`+code+`","message":"the control plane says so"}`)
			res := callTool(t, r.connect(t, mint(t, deployClaims())), "apply_schema_plan", map[string]any{"project": "shop", "environment": "staging", "plan": "p-1"})
			text := textOf(res)
			if !res.IsError || !strings.Contains(text, code+":") || !strings.Contains(text, "the control plane says so") || !strings.Contains(text, deployAdvice[code]) {
				t.Errorf("result error=%v %q", res.IsError, text)
			}
			wantResult := mcpserver.ResultDenied
			if status >= 500 {
				wantResult = mcpserver.ResultError
			}
			if e := r.audit.all(); len(e) != 1 || e[0].Result != wantResult {
				t.Errorf("audit %+v, want %s", e, wantResult)
			}
		})
	}
}

func TestACompileFailureNamesTheFilesAndLines(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(422, `{"error":"compile_failed","message":"The schema did not compile","diagnostics":[{"file":"schema/a.ts","line":12,"message":"unknown field kind"},{"file":"schema/b.ts","line":null,"message":"no default export"}]}`)
	res := callTool(t, r.connect(t, mint(t, deployClaims())), "plan_schema_change", map[string]any{
		"project": "shop", "environment": "preview", "base": nil, "files": []map[string]any{{"path": "schema/a.ts", "content": "x"}},
	})
	text := textOf(res)
	for _, want := range []string{"[schema/a.ts line 12: unknown field kind]", "[schema/b.ts: no default export]"} {
		if !res.IsError || !strings.Contains(text, want) {
			t.Errorf("result lacks %q: %s", want, text)
		}
	}
}

func TestADeployCall401IsTheClientsChallengeAndAFault403IsNotTheTokensFault(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(401, `{"error":"invalid_token"}`)
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_schema_source","arguments":{"project":"shop","environment":"staging"}}}`
	resp := r.post(t, authHeader(mint(t, deployClaims())), call)
	if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Errorf("status %d challenge %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	r2 := newRig(t, 0)
	r2.cp.reply(403, `{"error":"invalid_proof"}`)
	res := callTool(t, r2.connect(t, mint(t, deployClaims())), "get_schema_source", map[string]any{"project": "shop", "environment": "staging"})
	if !res.IsError || !strings.Contains(textOf(res), "server fault") {
		t.Errorf("invalid proof: %q", textOf(res))
	}
}

func TestADeployAnswerThatDoesNotNameTheCallerIsNotTrusted(t *testing.T) {
	r := newRig(t, 0)
	r.cp.mu.Lock()
	r.cp.subject = "someone-else"
	r.cp.mu.Unlock()
	res := callTool(t, r.connect(t, mint(t, deployClaims())), "get_schema_source", map[string]any{"project": "shop", "environment": "staging"})
	if !res.IsError {
		t.Errorf("an answer for another subject was returned: %s", textOf(res))
	}
	r.cp.mu.Lock()
	r.cp.subject, r.cp.noSubject = "", true
	r.cp.mu.Unlock()
	if res := callTool(t, r.connect(t, mint(t, deployClaims())), "get_schema_source", map[string]any{"project": "shop", "environment": "staging"}); !res.IsError {
		t.Errorf("an answer with no verified subject was returned")
	}
}

func TestEachDeployCallWritesOneAuditLineWithTheToolName(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":[]}`)
	cs := r.connect(t, mint(t, deployClaims()))
	for _, tool := range []string{"list_migrations", "list_deploy_plans"} {
		callTool(t, cs, tool, map[string]any{"project": "shop", "environment": "staging", "plan": "p-1"})
	}
	e := r.audit.all()
	if len(e) != 2 || e[0].Tool != "list_migrations" || e[1].Tool != "list_deploy_plans" {
		t.Fatalf("audit %+v", e)
	}
	for _, line := range e {
		if line.Sub != testSub || line.ClientID != "client-1" || line.Surface != mcpserver.SurfacePlatform || line.Result != mcpserver.ResultOK {
			t.Errorf("audit line %+v", line)
		}
	}
}

func TestDeployCallsUseTheInFlightLimit(t *testing.T) {
	r := newRig(t, 1)
	gate := make(chan struct{})
	r.cp.mu.Lock()
	r.cp.gate = gate
	r.cp.mu.Unlock()
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	cs := r.connect(t, mint(t, deployClaims()))
	args := map[string]any{"project": "shop", "environment": "staging"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "get_schema_source", Arguments: args})
	}()
	waitForRequests(t, r.cp, 1)
	busy := callTool(t, cs, "list_migrations", args)
	if !busy.IsError || !strings.Contains(textOf(busy), "too many tool calls in flight") {
		t.Errorf("second call: %q", textOf(busy))
	}
	release()
	<-done
	if n := len(r.cp.requests()); n != 1 {
		t.Errorf("%d control plane calls, want 1: the throttled call must not reach it", n)
	}
}

func bigFile(n int) string { return strings.Repeat("a", n) }

func TestRequestsUpTo4MiBAreSentAndLargerOnesAreRefusedBeforeTheControlPlane(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":{"id":"p"}}`)
	cs := r.connect(t, mint(t, deployClaims()))
	plan := func(size int) *sdk.CallToolResult {
		return callTool(t, cs, "plan_schema_change", map[string]any{
			"project": "shop", "environment": "staging", "base": nil, "files": []map[string]any{{"path": "schema/a.ts", "content": bigFile(size)}},
		})
	}
	if res := plan(3 << 20); res.IsError {
		t.Fatalf("a 3 MiB call was refused: %.200s", textOf(res))
	}
	if got := r.cp.only(t); len(got.body) < 3<<20 {
		t.Errorf("control plane got %d bytes, want the whole 3 MiB", len(got.body))
	}
	res := plan(4<<20 + 10)
	if !res.IsError || !strings.Contains(textOf(res), "too_large") {
		t.Errorf("a call over 4 MiB: error=%v %.200s", res.IsError, textOf(res))
	}
	if n := len(r.cp.requests()); n != 1 {
		t.Errorf("%d control plane calls, want 1: the oversized call must not be sent", n)
	}
}

func TestDeployAnswersUpTo8MiBAreReturnedAndTheOtherRoutesKeepTheirLimit(t *testing.T) {
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, deployClaims()))
	args := map[string]any{"project": "shop", "environment": "staging"}
	r.cp.reply(200, `{"data":{"sql":"`+bigFile(5<<20)+`"}}`)
	if res := callTool(t, cs, "get_schema_source", args); res.IsError || len(textOf(res)) < 5<<20 {
		t.Errorf("a 5 MiB deploy answer: error=%v %d bytes", res.IsError, len(textOf(res)))
	}
	r.cp.reply(200, `{"data":{"sql":"`+bigFile(8<<20)+`"}}`)
	if res := callTool(t, cs, "get_schema_source", args); !res.IsError || !strings.Contains(textOf(res), "8 MiB") {
		t.Errorf("a deploy answer over 8 MiB: error=%v %.200s", res.IsError, textOf(res))
	}
	r.cp.reply(200, `{"data":[{"id":"o","name":"`+bigFile(2<<20)+`","role":"owner"}]}`)
	if res := callTool(t, cs, "list_organizations", nil); !res.IsError {
		t.Errorf("an account answer over 1 MiB was returned")
	}
}

func TestAReadOnlyTokensRequestBodyKeepsTheSDKLimit(t *testing.T) {
	r := newRig(t, 0)
	cs := r.connect(t, mint(t, claims()))
	args := map[string]any{"project": "shop", "pad": bigFile(5 << 20)}
	if res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "get_project", Arguments: args}); err == nil && !res.IsError {
		t.Errorf("a 5 MiB request from a read only token was accepted")
	}
}

// bigPlanCall is a plan_schema_change request of about 5 MiB: over the SDK's 4 MiB limit and under the
// deploy limit. A handler with the deploy limit reads it (and the tool refuses it as too_large); one
// without answers 413.
func bigPlanCall() string {
	args, _ := json.Marshal(map[string]any{"project": "shop", "environment": "staging", "files": []map[string]any{{"path": "a.ts", "content": bigFile(5 << 20)}}})
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"plan_schema_change","arguments":` + string(args) + `}}`
}

func bearerHeader(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

func TestATokenClaimingDeployIsGivenTheDeployLimitOnlyOnceTheControlPlaneAcceptedIt(t *testing.T) {
	r := newRig(t, 0)
	// The token's signature is never checked here, so mcp:deploy in it is only a claim.
	forged := mint(t, deployClaims())
	if got := r.post(t, bearerHeader(forged), bigPlanCall()).StatusCode; got != http.StatusRequestEntityTooLarge {
		t.Errorf("an unconfirmed token claiming mcp:deploy: status %d, want 413 (the default limit)", got)
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want 0: an oversized forged request must not reach it", n)
	}
	r.post(t, bearerHeader(forged), listOrgsCall)
	if n := len(r.cp.requests()); n != 1 {
		t.Fatalf("%d control plane calls, want 1", n)
	}
	if got := r.post(t, bearerHeader(forged), bigPlanCall()).StatusCode; got != http.StatusOK {
		t.Errorf("a token the control plane accepted: status %d, want 200 (the deploy limit)", got)
	}
	other := mint(t, with(deployClaims(), "sub", "someone-else"))
	if got := r.post(t, bearerHeader(other), bigPlanCall()).StatusCode; got != http.StatusRequestEntityTooLarge {
		t.Errorf("another token, never confirmed: status %d, want 413", got)
	}
}

func TestATokenTheControlPlaneRefusedLosesTheDeployLimit(t *testing.T) {
	r := newRig(t, 0)
	token := mint(t, deployClaims())
	r.post(t, bearerHeader(token), listOrgsCall)
	if got := r.post(t, bearerHeader(token), bigPlanCall()).StatusCode; got != http.StatusOK {
		t.Fatalf("confirmed token: status %d, want 200", got)
	}
	r.cp.reply(http.StatusUnauthorized, `{"error":"invalid_token"}`)
	r.post(t, bearerHeader(token), listOrgsCall)
	if got := r.post(t, bearerHeader(token), bigPlanCall()).StatusCode; got != http.StatusRequestEntityTooLarge {
		t.Errorf("after a 401 from the control plane: status %d, want 413", got)
	}
}

// destructiveCalls are the calls that can drop data, each with the arguments that would do it.
var destructiveCalls = []routeCase{
	{"plan_schema_change", map[string]any{"base": nil, "files": []map[string]any{{"path": "schema/a.ts", "content": "x"}}, "allow_destructive": true}, "", "", ""},
	{"apply_schema_plan", map[string]any{"plan": "p-1"}, "", "", ""},
	{"rollback_schema", map[string]any{"allow_destructive": true}, "", "", ""},
	{"rollback_schema", map[string]any{"plan": "p-1"}, "", "", ""},
}

func TestAReadOrWriteGrantCannotReachADestructiveCallEvenByNamingTheTool(t *testing.T) {
	for _, tc := range []struct {
		name   string
		claims jwt.MapClaims
	}{
		{"read only", claims()},
		{"read and write", writeClaims()},
		{"deploy without write", with(claims(), "scope", "mcp:read mcp:deploy org:o1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, 0)
			cs := r.connect(t, mint(t, tc.claims))
			for _, c := range destructiveCalls {
				if res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: c.tool, Arguments: c.input()}); err == nil && !res.IsError {
					t.Errorf("%s with %v: %s", c.tool, c.args, textOf(res))
				}
			}
			if n := len(r.cp.requests()); n != 0 {
				t.Errorf("%d control plane calls, want none", n)
			}
		})
	}
}

func TestAllowDestructiveIsOffUnlessTheAgentSendsItTrue(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":{"id":"p"}}`)
	cs := r.connect(t, mint(t, deployClaims()))
	base := map[string]any{"project": "shop", "environment": "staging", "base": nil, "files": []map[string]any{{"path": "schema/a.ts", "content": "x"}}}
	for _, flag := range []any{nil, false} {
		args := map[string]any{}
		for k, v := range base {
			args[k] = v
		}
		if flag != nil {
			args["allow_destructive"] = flag
		}
		if res := callTool(t, cs, "plan_schema_change", args); res.IsError {
			t.Fatalf("plan with allow_destructive %v: %s", flag, textOf(res))
		}
	}
	for _, got := range r.cp.requests() {
		if strings.Contains(string(got.body), "allow_destructive") {
			t.Errorf("a plan without the flag sent it: %s", got.body)
		}
	}
}

func TestADestructiveToolSaysWhatItDestroysAndTheOthersDoNotPromiseSafety(t *testing.T) {
	r := newRig(t, 0)
	listed := toolNamesOf(t, r.connect(t, mint(t, deployClaims())))
	for _, name := range []string{"rollback_schema", "apply_schema_plan", "plan_schema_change"} {
		desc := strings.ToLower(listed[name].Description)
		if !strings.Contains(desc, "allow_destructive") {
			t.Errorf("%s does not tell the agent about allow_destructive: %s", name, listed[name].Description)
		}
	}
	if strings.Contains(listed["plan_schema_change"].Description, "is refused."+deployRules) {
		t.Errorf("plan_schema_change still says a destructive change is always refused")
	}
	raw, _ := json.Marshal(listed["rollback_schema"].InputSchema)
	if !strings.Contains(string(raw), "allow_destructive") || !strings.Contains(string(raw), `"plan"`) {
		t.Errorf("rollback_schema input schema: %s", raw)
	}
}

// base_moved and not_found come from the schema, function and site routes alike, so their advice must
// name the path of the tool that was called, not only the schema's.
func TestSharedRefusalAdviceNamesNoOneToolsNextStep(t *testing.T) {
	cases := []struct{ tool, code, want string }{
		{"publish_site", "base_moved", "stage_site_files"},
		{"deploy_functions", "base_moved", "get_function_source"},
		{"apply_schema_plan", "not_found", "plan"},
	}
	for _, c := range cases {
		t.Run(c.tool+"/"+c.code, func(t *testing.T) {
			r := newRig(t, 0)
			r.cp.reply(409, `{"error":"`+c.code+`"}`)
			in := map[string]any{"project": "shop", "environment": "staging", "plan": "p-1"}
			if c.tool == "publish_site" {
				in = map[string]any{"project": "shop", "environment": "staging", "draft": "d-1"}
			}
			text := textOf(callTool(t, r.connect(t, mint(t, deployClaims())), c.tool, in))
			if !strings.Contains(text, c.want) {
				t.Errorf("%s advice for %s does not say %q: %q", c.code, c.tool, c.want, text)
			}
		})
	}
}

// A refusal code the deploy contract does not list, such as one the schema engine raised, reaches the
// agent as itself, never as the account service's guess from the status alone.
func TestAnUnlistedDeployRefusalReachesTheAgentAsItself(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(409, `{"error":"some_engine_refusal","message":"the engine says no"}`)
	text := textOf(callTool(t, r.connect(t, mint(t, deployClaims())), "rollback_schema", map[string]any{"project": "shop", "environment": "staging", "allow_destructive": true}))
	if !strings.Contains(text, "some_engine_refusal:") || !strings.Contains(text, "the engine says no") || strings.Contains(text, "slug") {
		t.Errorf("text %q", text)
	}
}

func TestARollbackThatWouldLoseDataSaysToFixForward(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(409, `{"error":"data_not_restorable","message":"This migration dropped posts.body"}`)
	text := textOf(callTool(t, r.connect(t, mint(t, deployClaims())), "rollback_schema", map[string]any{"project": "shop", "environment": "staging", "allow_destructive": true}))
	if !strings.Contains(text, "data_not_restorable:") || !strings.Contains(text, "fix it forward") {
		t.Errorf("text %q", text)
	}
}
