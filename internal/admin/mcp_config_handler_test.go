package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
	"github.com/supatype/server/internal/proxy"
)

func mcpApp() *proxy.AppMCP {
	return &proxy.AppMCP{Enabled: true, ConsentURL: "https://app.example/consent", Models: []proxy.AppMCPModel{
		{Model: "Task", Schema: "public", Table: "task", Description: "A to-do", ToolPrefix: "task", Operations: []string{"read", "create", "delete"},
			Key: []string{"id"}, Fields: []proxy.AppMCPField{{Name: "id", Type: "uuid", Readable: true}}, Versions: true},
		{Model: "Note", Table: "note", Operations: []string{"read"}},
	}}
}

type mcpRig struct {
	app     *proxy.AppMCP
	store   apiconfig.MCPSwitchStore
	handler http.Handler
}

func newMCPRig(t *testing.T) *mcpRig {
	t.Helper()
	return newMCPRigFor(t, &config.Config{Mode: "dev", ServiceRoleKey: serviceKey})
}

func newMCPRigFor(t *testing.T, cfg *config.Config) *mcpRig {
	t.Helper()
	r := &mcpRig{app: mcpApp(), store: apiconfig.NewFileMCPSwitchStore(filepath.Join(t.TempDir(), "sw.json"))}
	r.handler = mcpHandler(t, cfg, r.store, func(*http.Request) *proxy.AppMCP { return r.app })
	return r
}

func (r *mcpRig) call(method, body string, header ...string) (int, map[string]any) {
	req := httptest.NewRequest(method, "/config/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+serviceKey)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestMCPConfigReportsWhatTheSchemaDeclares(t *testing.T) {
	r := newMCPRig(t)
	code, body := r.call(http.MethodGet, "")
	if code != http.StatusOK || body["enabled"] != true {
		t.Fatalf("status %d %v", code, body)
	}
	models := body["models"].([]any)
	if len(models) != 2 || models[0].(map[string]any)["model"] != "Task" {
		t.Errorf("models = %v", models)
	}
	if d := body["disabled_operations"].(map[string]any); len(d) != 0 {
		t.Errorf("disabled_operations = %v, want {}", d)
	}
}

func TestMCPConfigReportsOffWhenThereIsNoAppSection(t *testing.T) {
	r := newMCPRig(t)
	r.app = nil
	code, body := r.call(http.MethodGet, "")
	if code != http.StatusOK || body["enabled"] != false || len(body["models"].([]any)) != 0 {
		t.Errorf("status %d %v", code, body)
	}
}

func TestMCPConfigPatchReplacesAndRoundTrips(t *testing.T) {
	r := newMCPRig(t)
	code, body := r.call(http.MethodPatch, `{"disabled_operations":{"Task":["delete","delete"],"Note":"all"}}`)
	d, _ := body["disabled_operations"].(map[string]any)
	if code != http.StatusOK || d["Note"] != "all" || len(d["Task"].([]any)) != 1 {
		t.Fatalf("status %d %v", code, body)
	}
	_, got := r.call(http.MethodGet, "")
	if got["disabled_operations"].(map[string]any)["Note"] != "all" {
		t.Errorf("get after patch = %v", got)
	}
	// Replace, not merge: the next patch drops Note, and an empty list is no entry.
	_, body = r.call(http.MethodPatch, `{"disabled_operations":{"Task":[]}}`)
	if d := body["disabled_operations"].(map[string]any); len(d) != 0 {
		t.Errorf("after replace = %v, want {}", d)
	}
	if code, _ := r.call(http.MethodPatch, `{"disabled_operations":{"*":"all"}}`); code != http.StatusOK {
		t.Errorf("* all refused: %d", code)
	}
	if code, _ := r.call(http.MethodPatch, `{"disabled_operations":{"*":["delete"]}}`); code != http.StatusOK {
		t.Errorf("* with a declared operation refused: %d", code)
	}
}

func TestMCPConfigRefusals(t *testing.T) {
	cases := map[string]struct {
		body string
		want string
	}{
		"undeclared model":      {`{"disabled_operations":{"Ghost":["read"]}}`, `model "Ghost" is not exposed to the app MCP (exposed: Note, Task)`},
		"undeclared operation":  {`{"disabled_operations":{"Note":["delete"]}}`, `model "Note" does not declare operation "delete" (declared: read)`},
		"unknown operation":     {`{"disabled_operations":{"Task":["drop"]}}`, `does not declare operation "drop"`},
		"star undeclared op":    {`{"disabled_operations":{"*":["publish"]}}`, `model "*" does not declare operation "publish" (declared: create, delete, read)`},
		"not all":               {`{"disabled_operations":{"Task":"none"}}`, `"none" is not recognised`},
		"number":                {`{"disabled_operations":{"Task":5}}`, `must be "all" or a list`},
		"null entry":            {`{"disabled_operations":{"Task":null}}`, `must be "all" or a list`},
		"list of non-strings":   {`{"disabled_operations":{"Task":[1]}}`, `must be "all" or a list`},
		"missing field":         {`{}`, `disabled_operations is required`},
		"null field":            {`{"disabled_operations":null}`, `disabled_operations is required`},
		"unknown top-level key": {`{"disabled_operations":{},"extra":1}`, `invalid JSON`},
		"not json":              {`nope`, `invalid JSON`},
	}
	for name, c := range cases {
		r := newMCPRig(t)
		if err := r.store.Set(context.Background(), "local", apiconfig.MCPSwitch{"Note": {All: true}}); err != nil {
			t.Fatal(err)
		}
		code, body := r.call(http.MethodPatch, c.body)
		msg, _ := body["error"].(string)
		if code != http.StatusBadRequest || !strings.Contains(msg, c.want) {
			t.Errorf("%s: status %d %q, want 400 containing %q", name, code, msg, c.want)
		}
		if kept, _ := r.store.Get(context.Background(), "local"); !kept["Note"].All {
			t.Errorf("%s: a refused patch changed the stored switch: %v", name, kept)
		}
	}
}

func TestMCPConfigWithNoSectionRefusesEveryModel(t *testing.T) {
	r := newMCPRig(t)
	r.app = nil
	code, body := r.call(http.MethodPatch, `{"disabled_operations":{"Task":["read"]}}`)
	if code != http.StatusBadRequest || !strings.Contains(body["error"].(string), "(exposed: none)") {
		t.Errorf("status %d %v", code, body)
	}
	if code, _ := r.call(http.MethodPatch, `{"disabled_operations":{}}`); code != http.StatusOK {
		t.Errorf("clearing should always work, got %d", code)
	}
}

func TestMCPConfigKeepsTenantsApart(t *testing.T) {
	r := newMCPRigFor(t, &config.Config{Mode: "managed", TenantMasterSecret: "master", ServiceRoleKey: serviceKey})
	r.call(http.MethodPatch, `{"disabled_operations":{"Note":"all"}}`, "X-Supatype-Tenant", "acme")
	_, other := r.call(http.MethodGet, "", "X-Supatype-Tenant", "globex")
	if d := other["disabled_operations"].(map[string]any); len(d) != 0 {
		t.Errorf("globex saw %v", d)
	}
	_, mine := r.call(http.MethodGet, "", "X-Supatype-Tenant", "acme")
	if mine["disabled_operations"].(map[string]any)["Note"] != "all" {
		t.Errorf("acme lost its switch: %v", mine)
	}
}

// A switch for something the schema later dropped is not reported: Studio shows only what it can act on.
func TestMCPConfigHidesWhatTheSchemaDropped(t *testing.T) {
	r := newMCPRig(t)
	_ = r.store.Set(context.Background(), "local", apiconfig.MCPSwitch{
		"Gone": {All: true}, "Task": {Operations: []string{"delete", "publish"}}})
	_, body := r.call(http.MethodGet, "")
	d := body["disabled_operations"].(map[string]any)
	if _, ok := d["Gone"]; ok || len(d["Task"].([]any)) != 1 {
		t.Errorf("disabled_operations = %v, want only Task delete", d)
	}
}

type failingMCPStore struct{ err error }

func (f failingMCPStore) Get(context.Context, string) (apiconfig.MCPSwitch, error) { return nil, f.err }
func (f failingMCPStore) Set(context.Context, string, apiconfig.MCPSwitch) error   { return f.err }

func TestMCPConfigStoreFailures(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		status int
	}{"down": {errors.New("boom"), 500}, "unavailable": {apiconfig.ErrUnavailable, 503}} {
		for _, method := range []string{http.MethodGet, http.MethodPatch} {
			r := newMCPRig(t)
			r.handler = mcpHandler(t, &config.Config{Mode: "dev", ServiceRoleKey: serviceKey}, failingMCPStore{c.err}, func(*http.Request) *proxy.AppMCP { return mcpApp() })
			if code, _ := r.call(method, `{"disabled_operations":{}}`); code != c.status {
				t.Errorf("%s %s: status %d, want %d", name, method, code, c.status)
			}
		}
	}
}

func TestMCPConfigMethodsAuthAndNoStore(t *testing.T) {
	r := newMCPRig(t)
	if code, _ := r.call(http.MethodPost, `{}`); code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d", code)
	}
	// Same auth as /config/rest: a service role key outside dev mode.
	locked := mcpHandler(t, &config.Config{Mode: "managed", ServiceRoleKey: "secret"}, r.store, nil)
	for _, auth := range []string{"", "Bearer wrong"} {
		req := httptest.NewRequest(http.MethodGet, "/config/mcp", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		locked.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("auth %q: status %d, want 403", auth, rec.Code)
		}
	}
	none := mcpHandler(t, &config.Config{Mode: "dev", ServiceRoleKey: serviceKey}, nil, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/config/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+serviceKey)
	none.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no store: status %d, want 503", rec.Code)
	}
}

// mcpHandler mounts the admin API with the app MCP switch and nothing else of interest.
func mcpHandler(t *testing.T, cfg *config.Config, store apiconfig.MCPSwitchStore, app func(*http.Request) *proxy.AppMCP) http.Handler {
	t.Helper()
	ks := keyspacetest.New()
	return Handler(Deps{
		Store: apiconfig.NewFileStore(filepath.Join(t.TempDir(), "api.json")), Config: cfg,
		Cache: ks, Platform: ks, MCPSwitch: store, MCPApp: app,
	})
}

// Studio draws its switch from this one answer, so each model is the manifest's own entry and the
// consent URL rides along, null when the project has none.
func TestMCPConfigAnswersWithFullModelsAndConsentURL(t *testing.T) {
	r := newMCPRig(t)
	for _, method := range []string{http.MethodGet, http.MethodPatch} {
		_, body := r.call(method, `{"disabled_operations":{}}`)
		task := body["models"].([]any)[0].(map[string]any)
		for _, k := range []string{"model", "schema", "table", "description", "tool_prefix", "operations", "key", "fields", "confirm_delete", "versions"} {
			if _, ok := task[k]; k != "confirm_delete" && !ok {
				t.Errorf("%s: model entry lacks %q: %v", method, k, task)
			}
		}
		if task["tool_prefix"] != "task" || task["versions"] != true || len(task["fields"].([]any)) != 1 {
			t.Errorf("%s: model = %v", method, task)
		}
		if body["consent_url"] != "https://app.example/consent" {
			t.Errorf("%s: consent_url = %v", method, body["consent_url"])
		}
	}
	r.app.ConsentURL = ""
	if _, body := r.call(http.MethodGet, ""); body["consent_url"] != nil {
		t.Errorf("consent_url = %v, want null", body["consent_url"])
	}
	r.app = nil
	if _, body := r.call(http.MethodGet, ""); body["consent_url"] != nil {
		t.Errorf("no section: consent_url = %v, want null", body["consent_url"])
	}
}

// Cloud delivers the effective app MCP settings as the full mcp_app entry, so the admin view
// reports every setting, not only the disabled operations.
func TestMCPConfigAnswersWithTheFullEffectiveAppMCPEntry(t *testing.T) {
	r := newMCPRig(t)
	r.app.Name = "Acme Tasks"
	r.app.Instructions = "Manage tasks."
	r.app.DynamicRegistration = nil
	r.app.Limits = &proxy.AppMCPLimits{PerUserInFlight: 3, PerUserPerMinute: 90}
	_, body := r.call(http.MethodGet, "")
	if body["name"] != "Acme Tasks" || body["instructions"] != "Manage tasks." || body["dynamic_registration"] != true {
		t.Errorf("settings = %v", body)
	}
	limits, _ := body["limits"].(map[string]any)
	if limits["per_user_in_flight"] != float64(3) || limits["per_user_per_minute"] != float64(90) {
		t.Errorf("limits = %v", body["limits"])
	}
	r.app.DynamicRegistration = new(bool)
	_, body = r.call(http.MethodGet, "")
	if body["dynamic_registration"] != false {
		t.Errorf("explicit false dynamic_registration = %v", body["dynamic_registration"])
	}
	r.app.Limits = nil
	_, body = r.call(http.MethodGet, "")
	if body["limits"] != nil {
		t.Errorf("absent limits = %v, want null", body["limits"])
	}
}

// A per-project gateway answers for its own project whatever tenant header the caller sends, so a
// forged header cannot name a project with an empty switch.
func TestMCPConfigOnAProjectGatewayIgnoresTheTenantHeader(t *testing.T) {
	store := apiconfig.NewFileMCPSwitchStore(filepath.Join(t.TempDir(), "sw.json"))
	h := mcpHandler(t, &config.Config{Mode: "dev", ServiceRoleKey: serviceKey, ManagedProjectRef: "acme"}, store, func(*http.Request) *proxy.AppMCP { return mcpApp() })
	patch := httptest.NewRequest(http.MethodPatch, "/config/mcp", strings.NewReader(`{"disabled_operations":{"Note":"all"}}`))
	patch.Header.Set("Authorization", "Bearer "+serviceKey)
	h.ServeHTTP(httptest.NewRecorder(), patch)

	get := httptest.NewRequest(http.MethodGet, "/config/mcp", nil)
	get.Header.Set("Authorization", "Bearer "+serviceKey)
	get.Header.Set("X-Supatype-Tenant", "globex")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, get)
	if !strings.Contains(rec.Body.String(), `"Note":"all"`) {
		t.Errorf("a forged tenant header reached another switch: %s", rec.Body.String())
	}
	if sw, _ := store.Get(context.Background(), "acme"); !sw["Note"].All {
		t.Errorf("the switch was not stored under the project: %v", sw)
	}
}

// A self-host gateway has no signature check, so the tenant header is the caller's: it must not pick
// the switch that is read or written.
func TestMCPConfigIgnoresACallerChosenTenantWithoutASignatureCheck(t *testing.T) {
	r := newMCPRig(t)
	r.call(http.MethodPatch, `{"disabled_operations":{"Note":"all"}}`)
	_, body := r.call(http.MethodGet, "", "X-Supatype-Tenant", "x")
	if body["disabled_operations"].(map[string]any)["Note"] != "all" {
		t.Errorf("a caller-chosen tenant escaped the switch: %v", body["disabled_operations"])
	}
}
