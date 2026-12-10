package platformmcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// writeModels is a project with one model that keeps drafts and one that does not.
const writeModels = `{"posts":{"table":"posts","drafts":true,"versions":true},"notes":{"table":"notes"}}`

const stagingRoute = "/internal/mcp/data/shop/staging"

// writeCase is one write tool, what it is called with, and the one gateway call it must make.
type writeCase struct {
	tool   string
	args   map[string]any
	method string
	target string
	body   string
}

var writeCases = []writeCase{
	{"create_record", map[string]any{"model": "notes", "values": map[string]any{"title": "x"}},
		http.MethodPost, "/studio/proxy/rest/v1/notes", `{"title":"x"}`},
	{"update_record", map[string]any{"model": "notes", "id": "5", "values": map[string]any{"title": "y"}},
		http.MethodPatch, "/studio/proxy/rest/v1/notes?id=eq.5", `{"title":"y"}`},
	{"delete_record", map[string]any{"model": "notes", "id": "5"},
		http.MethodDelete, "/studio/proxy/rest/v1/notes?id=eq.5", ``},
	{"save_draft", map[string]any{"model": "posts", "id": "5", "values": map[string]any{"title": "z"}},
		http.MethodPost, "/studio/proxy/rest/v1/rpc/create_draft", `{"model_table":"posts","record_id":"5","data":{"title":"z"}}`},
	{"publish", map[string]any{"model": "posts", "id": "5", "version": 2, "locales": []string{"en"}},
		http.MethodPost, "/studio/proxy/rest/v1/rpc/publish", `{"model_table":"posts","record_id":"5","version":2,"locales":["en"]}`},
	{"unpublish", map[string]any{"model": "posts", "id": "5", "locales": []string{"fr"}},
		http.MethodPost, "/studio/proxy/rest/v1/rpc/unpublish", `{"model_table":"posts","record_id":"5","locales":["fr"]}`},
	{"preview_link", map[string]any{"model": "posts", "id": "5", "ttl": 60},
		http.MethodPost, "/admin/preview-links", `{"model":"posts","recordId":"5","scope":"record","ttl":60}`},
}

func (c writeCase) input() map[string]any {
	in := map[string]any{"project": "shop", "environment": "staging"}
	for k, v := range c.args {
		in[k] = v
	}
	return in
}

func newWriteRig(t *testing.T) *dataRig {
	t.Helper()
	r := newDataRig(t, 0)
	r.relay.answers["/studio/models"] = writeModels
	r.relay.answers["/rpc/create_draft"] = `null`
	r.relay.answers["/rpc/publish"] = `null`
	r.relay.answers["/rpc/unpublish"] = `null`
	r.relay.answers["/admin/preview-links"] = `{"code":"abc","id":"l1"}`
	return r
}

func sameJSON(t *testing.T, got, want string) {
	t.Helper()
	if want == "" {
		if got != "" {
			t.Errorf("body %q, want none", got)
		}
		return
	}
	var g, w any
	if json.Unmarshal([]byte(got), &g) != nil || json.Unmarshal([]byte(want), &w) != nil {
		t.Fatalf("body %q or %q is not JSON", got, want)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Errorf("body %s, want %s", gb, wb)
	}
}

func TestEachWriteToolReachesTheRelayWithItsMethodPathBodyProjectAndEnvironment(t *testing.T) {
	for _, c := range writeCases {
		t.Run(c.tool, func(t *testing.T) {
			r := newWriteRig(t)
			token := mint(t, writeClaims())
			res := callTool(t, r.connect(t, token), c.tool, c.input())
			if res.IsError {
				t.Fatalf("%s: %s", c.tool, textOf(res))
			}
			calls := r.relay.requests()
			last := calls[len(calls)-1]
			if last.method != c.method || last.uri != stagingRoute+c.target || last.auth != "Bearer "+token {
				t.Errorf("data call %s %s, want %s %s as the caller", last.method, last.uri, c.method, stagingRoute+c.target)
			}
			sameJSON(t, last.body, c.body)
			if c.tool != "preview_link" && last.mode != "studio" {
				t.Errorf("acting mode %q, want studio: the platform never elevates unasked", last.mode)
			}
			for _, call := range calls {
				if !strings.HasPrefix(call.uri, stagingRoute+"/") {
					t.Errorf("call %s is not on shop's staging route", call.uri)
				}
			}
		})
	}
}

func TestEveryWriteToolIsCoveredAndTitled(t *testing.T) {
	r := newWriteRig(t)
	listed, err := r.connect(t, mint(t, writeClaims())).ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	titles := map[string]string{}
	for _, tool := range listed.Tools {
		titles[tool.Name] = tool.Title
	}
	want := map[string]string{
		"create_record": "Create a record", "update_record": "Update a record", "delete_record": "Delete a record",
		"save_draft": "Save a draft", "publish": "Publish a record", "unpublish": "Unpublish a record", "preview_link": "Create a preview link",
	}
	if len(writeCases) != len(want) {
		t.Fatalf("%d write cases for %d write tools", len(writeCases), len(want))
	}
	for _, c := range writeCases {
		if titles[c.tool] == "" || titles[c.tool] != want[c.tool] {
			t.Errorf("%s has title %q, want %q", c.tool, titles[c.tool], want[c.tool])
		}
	}
}

func TestAWriteIsCountedAndAuditedLikeARead(t *testing.T) {
	for _, c := range writeCases {
		t.Run(c.tool, func(t *testing.T) {
			r := newWriteRig(t)
			if res := callTool(t, r.connect(t, mint(t, writeClaims())), c.tool, c.input()); res.IsError {
				t.Fatalf("%s: %s", c.tool, textOf(res))
			}
			if got := r.usage.all(); len(got) != 1 || got[0] != (usageSeen{"shop-staging", mcpserver.SurfacePlatform}) {
				t.Errorf("counted %+v, want one platform call for shop-staging", got)
			}
			e := r.audit.all()
			if len(e) != 1 || e[0].Tool != c.tool || e[0].Tenant != "shop-staging" || e[0].Surface != mcpserver.SurfacePlatform ||
				e[0].Sub != testSub || e[0].Result != mcpserver.ResultOK {
				t.Errorf("audit %+v, want one ok platform line for %s on shop-staging", e, c.tool)
			}
		})
	}
}

func TestAReadOnlyGrantRefusalSurfacesForEveryWriteToolAndIsCountedAndAudited(t *testing.T) {
	for _, c := range writeCases {
		t.Run(c.tool, func(t *testing.T) {
			r := newWriteRig(t)
			r.relay.refusing("/studio/auth/verify", 403, "read_only", true)
			res := callTool(t, r.connect(t, mint(t, writeClaims())), c.tool, c.input())
			if !res.IsError || !strings.Contains(textOf(res), "read access only") {
				t.Fatalf("result %q, want the read_only refusal as a tool error", textOf(res))
			}
			if n := len(r.relay.requests()); n != 1 {
				t.Errorf("%d relay calls, want only the verify: nothing may reach the data route", n)
			}
			if got := r.usage.all(); len(got) != 1 || got[0].tenant != "shop-staging" {
				t.Errorf("counted %+v, want one call for shop-staging", got)
			}
			if e := r.audit.all(); len(e) != 1 || e[0].Tool != c.tool || e[0].Result != mcpserver.ResultDenied {
				t.Errorf("audit %+v, want one denied line for %s", e, c.tool)
			}
		})
	}
}

func TestAnOpaqueTokenListsWritesAndTheControlPlanesRefusalReachesTheAgent(t *testing.T) {
	r := newWriteRig(t)
	r.relay.refusing("/studio/proxy/rest/v1/notes", 403, "read_only", true)
	cs := r.connect(t, "spt_"+strings.Repeat("a", 40))
	listed, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tool := range listed.Tools {
		seen[tool.Name] = true
	}
	for _, c := range writeCases {
		if !seen[c.tool] {
			t.Errorf("an opaque token is not offered %s", c.tool)
		}
	}
	res := callTool(t, cs, "create_record", map[string]any{"project": "shop", "model": "notes", "values": map[string]any{"a": 1}})
	if !res.IsError || !strings.Contains(textOf(res), "read access only") {
		t.Fatalf("result %q, want the control plane's read_only refusal", textOf(res))
	}
}

func TestAWriteScopedTokenIsNotOfferedWritesItsScopeLacks(t *testing.T) {
	r := newWriteRig(t)
	cs := r.connect(t, mint(t, claims()))
	res, err := cs.CallTool(t.Context(), writeCallParams("create_record"))
	if err == nil && !res.IsError {
		t.Fatal("a read scoped token called create_record")
	}
	if n := len(r.relay.requests()); n != 0 {
		t.Errorf("%d relay calls for a tool that is not listed", n)
	}
}

func writeCallParams(tool string) *sdk.CallToolParams {
	return &sdk.CallToolParams{Name: tool, Arguments: map[string]any{"project": "shop", "model": "notes", "values": map[string]any{"a": 1}}}
}
