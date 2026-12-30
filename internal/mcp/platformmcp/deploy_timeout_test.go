package platformmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// longCalls are the calls that build a plan, and so get the long timeout. Every other route keeps the short one.
var longCalls = map[string]bool{
	"plan_schema_change": true,
	"deploy_functions":   true,
	"rollback_schema":    true,
	"rollback_functions": true,
}

// A plan the agent names with an id to apply is not built again, so it is quick like every other call.
func isPlanBuild(c routeCase) bool {
	if !longCalls[c.tool] {
		return false
	}
	_, applies := c.args["plan"]
	return !applies
}

func requestOf(t *testing.T, c routeCase) deployRequest {
	t.Helper()
	for _, tool := range deployTools(deployGroups(true)) {
		if tool.name != c.tool {
			continue
		}
		raw, err := json.Marshal(c.input())
		if err != nil {
			t.Fatal(err)
		}
		req, err := tool.request(raw)
		if err != nil {
			t.Fatalf("%s: %v", c.tool, err)
		}
		return req
	}
	t.Fatalf("no tool %s", c.tool)
	return deployRequest{}
}

func TestOnlyTheCallsThatBuildAPlanAreGivenTheLongTimeout(t *testing.T) {
	for _, c := range routeCases {
		if got := requestOf(t, c).long; got != isPlanBuild(c) {
			t.Errorf("%s %v: long %v, want %v", c.tool, c.args, got, isPlanBuild(c))
		}
	}
	if defaultTimeout != 15*time.Second || planTimeout != 55*time.Second {
		t.Errorf("timeouts %v and %v, want 15s and 55s", defaultTimeout, planTimeout)
	}
}

func slowControlPlane(delay time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(delay)
		w.Header().Set(SubjectHeader, "u-1")
		_, _ = w.Write([]byte(`{"data":{}}`))
	}))
}

func sendWith(cp controlPlane, req deployRequest) (answer, error) {
	return tools{cp: cp}.sendDeploy(context.Background(), identity{Token: "tok"}, req, nil)
}

func TestASlowPlanCallOutlivesTheShortTimeoutAndAnotherCallDoesNot(t *testing.T) {
	srv := slowControlPlane(300 * time.Millisecond)
	defer srv.Close()
	cp := testControlPlane(srv.URL, http.DefaultClient)
	cp.limits = callLimits{short: 100 * time.Millisecond, long: 5 * time.Second}

	if _, err := sendWith(cp, deployRequest{method: http.MethodPost, path: "/schema/plan", long: true}); err != nil {
		t.Fatalf("plan call past the short timeout: %v", err)
	}
	_, err := sendWith(cp, deployRequest{method: http.MethodGet, path: "/schema/source"})
	if r, ok := err.(refusal); !ok || !strings.Contains(r.message, "could not be reached") {
		t.Errorf("a quick call past the short timeout gave %v, want the unreachable message", err)
	}
}

func TestAPlanCallThatRunsOutOfTimeIsNotToldTheServiceIsUnreachable(t *testing.T) {
	srv := slowControlPlane(500 * time.Millisecond)
	defer srv.Close()
	cp := testControlPlane(srv.URL, http.DefaultClient)
	cp.limits = callLimits{short: 100 * time.Millisecond, long: 200 * time.Millisecond}

	_, err := sendWith(cp, deployRequest{method: http.MethodPost, path: "/schema/plan", long: true})
	r, ok := err.(refusal)
	if !ok || r.denied {
		t.Fatalf("error %v, want a refusal that is not a denial", err)
	}
	if strings.Contains(r.message, "could not be reached") || !strings.Contains(r.message, "list_deploy_plans") || !strings.Contains(r.message, "get_deploy_plan") || !strings.Contains(r.message, "still be") {
		t.Errorf("message %q, want the plan may still be built and list_deploy_plans and get_deploy_plan named, not unreachable", r.message)
	}
}

func TestAPlanCallToAClosedServerIsStillUnreachable(t *testing.T) {
	srv := slowControlPlane(0)
	srv.Close()
	cp := testControlPlane(srv.URL, http.DefaultClient)
	_, err := sendWith(cp, deployRequest{method: http.MethodPost, path: "/schema/plan", long: true})
	if r, ok := err.(refusal); !ok || !strings.Contains(r.message, "could not be reached") {
		t.Errorf("error %v, want the unreachable message for a real connection failure", err)
	}
}
