package platformmcp

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/mcpproof"
)

const projectJSON = `{"ref":"abcd","slug":"shop","name":"Shop","organisationId":"o1","region":"eu","tier":"pro","status":"active"}`

func TestEveryToolHasATitleStatedInBothPlacesAndIsReadOnly(t *testing.T) {
	cs := newRig(t, 0).connect(t, mint(t, claims()))
	want := map[string]string{"list_organizations": "List organisations", "list_projects": "List projects", "get_project": "Get a project"}
	listed, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, tool := range listed.Tools {
		if _, account := want[tool.Name]; !account {
			continue
		}
		seen++
		if want[tool.Name] != tool.Title {
			t.Errorf("%s title %q, want %q", tool.Name, tool.Title, want[tool.Name])
		}
		a := tool.Annotations
		if a == nil || a.Title != tool.Title || !a.ReadOnlyHint {
			t.Errorf("%s annotations %+v: want the same title and readOnlyHint true", tool.Name, a)
		}
		if a == nil || a.DestructiveHint == nil || *a.DestructiveHint || a.OpenWorldHint == nil || *a.OpenWorldHint {
			t.Errorf("%s annotations %+v: want explicit destructiveHint false and openWorldHint false", tool.Name, a)
		}
	}
	if seen != len(want) {
		t.Fatalf("%d account tools listed, want %d", seen, len(want))
	}
}

func TestProofIsBoundToTheTokenMethodAndTarget(t *testing.T) {
	r := newRig(t, 0)
	token := mint(t, claims())
	cs := r.connect(t, token)
	structured(t, callTool(t, cs, "list_projects", map[string]any{"organisation": "o 1&x"}))
	got := r.cp.only(t)
	if got.auth != "Bearer "+token || got.method != http.MethodGet || got.uri != "/internal/mcp/account/projects?organisation=o+1%26x" {
		t.Fatalf("request %+v", got)
	}
	call := mcpproof.Call{Method: got.method, Target: got.uri, Tenant: "platform", Token: token}
	if !mcpproof.Verify(testKey, got.proof, call, time.Now()) {
		t.Errorf("proof %q does not verify for the exact token, method and target", got.proof)
	}
	for name, c := range map[string]mcpproof.Call{
		"another token":  {Method: call.Method, Target: call.Target, Tenant: "platform", Token: token + "x"},
		"another target": {Method: call.Method, Target: "/internal/mcp/account/organisations", Tenant: "platform", Token: token},
		"another tenant": {Method: call.Method, Target: call.Target, Tenant: "proj1", Token: token},
	} {
		if mcpproof.Verify(testKey, got.proof, c, time.Now()) {
			t.Errorf("proof verifies for %s", name)
		}
	}
}

func TestListOrganizationsSuccess(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":[{"id":"o1","name":"Acme","role":"admin"}]}`)
	out := structured(t, callTool(t, r.connect(t, mint(t, claims())), "list_organizations", nil))
	if got := string(out["organisations"]); got != `[{"id":"o1","name":"Acme","role":"admin"}]` {
		t.Errorf("organisations = %s", got)
	}
	if got := r.cp.only(t).uri; got != "/internal/mcp/account/organisations" {
		t.Errorf("route %s", got)
	}
}

func TestListProjectsSuccessWithAndWithoutOrganisation(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":[`+projectJSON+`]}`)
	cs := r.connect(t, mint(t, claims()))
	for _, args := range []map[string]any{nil, {"organisation": "o1"}} {
		out := structured(t, callTool(t, cs, "list_projects", args))
		if !strings.Contains(string(out["projects"]), `"slug":"shop"`) {
			t.Errorf("projects = %s", out["projects"])
		}
	}
	seen := r.cp.requests()
	if seen[0].uri != "/internal/mcp/account/projects" || seen[1].uri != "/internal/mcp/account/projects?organisation=o1" {
		t.Errorf("routes %v", seen)
	}
}

func TestGetProjectSuccessEscapesRefAndPassesEnvironment(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(200, `{"data":{"ref":"abcd","slug":"shop","name":"Shop","organisationId":"o1","region":"eu","tier":"pro","status":"active","environments":[{"name":"prod","status":"active","apiUrl":"https://abcd.example.test"}]}}`)
	cs := r.connect(t, mint(t, claims()))
	out := structured(t, callTool(t, cs, "get_project", map[string]any{"project": "a/b c", "environment": "prod"}))
	if !strings.Contains(string(out["project"]), `"apiUrl":"https://abcd.example.test"`) {
		t.Errorf("project = %s", out["project"])
	}
	if got := r.cp.only(t).uri; got != "/internal/mcp/account/projects/a%2Fb%20c?environment=prod" {
		t.Errorf("route %s", got)
	}
}

func TestGetProjectNeedsAProjectAndCallsNothingWithout(t *testing.T) {
	r := newRig(t, 0)
	res := callTool(t, r.connect(t, mint(t, claims())), "get_project", map[string]any{"project": " "})
	if !res.IsError || !strings.Contains(textOf(res), "project is required") {
		t.Errorf("result %q", textOf(res))
	}
	if n := len(r.cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}

func TestRefusalsAreToolErrorsTheAgentCanActOn(t *testing.T) {
	cases := []struct {
		name         string
		status       int
		body         string
		want, result string
	}{
		{"not granted", 403, `{"error":"not_granted"}`, "Ask the user to reconnect", mcpserver.ResultDenied},
		{"invalid proof", 403, `{"error":"invalid_proof"}`, "server fault", mcpserver.ResultError},
		{"not found", 404, `{"error":"not_found"}`, "Call list_projects", mcpserver.ResultDenied},
		{"ambiguous", 409, `{"error":"ambiguous_project","refs":["r1","r2"]}`, "one of these refs: r1, r2", mcpserver.ResultDenied},
		{"control plane down", 503, `oops`, "unavailable (status 503)", mcpserver.ResultError},
		{"unreadable answer", 200, `not json`, "could not read", mcpserver.ResultError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, 0)
			r.cp.reply(c.status, c.body)
			res := callTool(t, r.connect(t, mint(t, claims())), "get_project", map[string]any{"project": "shop"})
			if !res.IsError || !strings.Contains(textOf(res), c.want) {
				t.Errorf("result error=%v %q, want it to contain %q", res.IsError, textOf(res), c.want)
			}
			if e := r.audit.all(); len(e) != 1 || e[0].Result != c.result {
				t.Errorf("audit %+v, want result %s", e, c.result)
			}
		})
	}
}

func TestControlPlane401IsTheClientsChallengeNotAToolError(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(401, `{"error":"invalid_token"}`)
	resp := r.post(t, authHeader(mint(t, claims())), listOrgsCall)
	got := resp.Header.Get("WWW-Authenticate")
	if resp.StatusCode != 401 || !strings.Contains(got, "resource_metadata=") || !strings.Contains(got, `scope="mcp:read mcp:write mcp:deploy"`) {
		t.Errorf("status %d challenge %q", resp.StatusCode, got)
	}
	if e := r.audit.all(); len(e) != 1 || e[0].Result != mcpserver.ResultDenied {
		t.Errorf("audit %+v", e)
	}
}

func TestAuditLineUsesTheVerifiedSubjectAndThePlatformSurface(t *testing.T) {
	r := newRig(t, 0)
	structured(t, callTool(t, r.connect(t, mint(t, claims())), "list_organizations", nil))
	e := r.audit.all()
	if len(e) != 1 {
		t.Fatalf("%d audit lines, want 1", len(e))
	}
	if e[0].Sub != testSub || e[0].Tool != "list_organizations" || e[0].Surface != mcpserver.SurfacePlatform ||
		e[0].Tenant != "platform" || e[0].Result != mcpserver.ResultOK || e[0].ClientID != "client-1" {
		t.Errorf("audit %+v", e[0])
	}
}

func TestASubjectThatDiffersFromTheClaimIsRefused(t *testing.T) {
	r := newRig(t, 0)
	r.cp.mu.Lock()
	r.cp.subject = "someone-else"
	r.cp.mu.Unlock()
	res := callTool(t, r.connect(t, mint(t, claims())), "list_organizations", nil)
	e := r.audit.all()
	if !res.IsError || len(e) != 1 || e[0].Sub != "someone-else" || e[0].Result != mcpserver.ResultDenied {
		t.Errorf("error=%v audit %+v", res.IsError, e)
	}
}

func TestMissingSubjectHeaderIsRefused(t *testing.T) {
	r := newRig(t, 0)
	r.cp.mu.Lock()
	r.cp.noSubject = true
	r.cp.mu.Unlock()
	if res := callTool(t, r.connect(t, mint(t, claims())), "list_organizations", nil); !res.IsError {
		t.Errorf("an answer with no verified subject must not be trusted")
	}
}

func TestInFlightCapIsPerSubject(t *testing.T) {
	r := newRig(t, 1)
	gate := make(chan struct{})
	r.cp.mu.Lock()
	r.cp.gate = gate
	r.cp.mu.Unlock()
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	cs := r.connect(t, mint(t, claims()))
	other := r.connect(t, mint(t, with(claims(), "sub", "user-2")))
	var wg sync.WaitGroup
	results := make(chan *sdk.CallToolResult, 3)
	launch := func(c *sdk.ClientSession) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, _ := c.CallTool(context.Background(), &sdk.CallToolParams{Name: "list_organizations"})
			results <- res
		}()
	}
	launch(cs)
	waitForRequests(t, r.cp, 1)
	busy := callTool(t, cs, "list_organizations", nil)
	if !busy.IsError || !strings.Contains(textOf(busy), "too many tool calls in flight") {
		t.Errorf("second call by the same subject: %q", textOf(busy))
	}
	launch(other)
	waitForRequests(t, r.cp, 2)
	release()
	wg.Wait()
	var throttled int
	for _, e := range r.audit.all() {
		if e.Result == mcpserver.ResultThrottled {
			throttled++
			if e.Sub != testSub {
				t.Errorf("throttled call audited for %q", e.Sub)
			}
		}
	}
	if throttled != 1 {
		t.Errorf("%d throttled audit lines, want 1", throttled)
	}
	if n := len(r.cp.requests()); n != 2 {
		t.Errorf("%d control plane calls, want 2: the throttled call must not reach it", n)
	}
}

func waitForRequests(t *testing.T, f *fakeControlPlane, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.requests()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("control plane never got %d requests", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
