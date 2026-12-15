package siterebuild

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

// apiRig serves the routes with an access check that records the need of each call and admits the
// callers it is told to.
type apiRig struct {
	*rig
	h     http.Handler
	needs []studioauth.SiteRebuildNeed
	deny  map[studioauth.SiteRebuildNeed]bool
}

func newAPIRig(t *testing.T) *apiRig {
	a := &apiRig{rig: newRig(t), deny: map[studioauth.SiteRebuildNeed]bool{}}
	a.h = a.svc.Handler(func(w http.ResponseWriter, _ *http.Request, need studioauth.SiteRebuildNeed) (string, bool) {
		a.needs = append(a.needs, need)
		if a.deny[need] {
			studioauth.WriteErrorBody(w, http.StatusForbidden, "no")
			return "", false
		}
		return "user-3", true
	})
	return a
}

func (a *apiRig) call(method, path, body string) (int, map[string]json.RawMessage) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	var out map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func errorCode(body map[string]json.RawMessage) string {
	var code string
	_ = json.Unmarshal(body["error"], &code)
	return code
}

func TestEachRouteAsksForTheNeedTheContractGivesIt(t *testing.T) {
	a := newAPIRig(t)
	a.fold(posts(1))
	id := a.row(`status = 'pending'`).ID
	calls := []struct {
		method, path string
		need         studioauth.SiteRebuildNeed
	}{
		{"GET", Base, studioauth.RebuildRead},
		{"GET", Base + "/" + id, studioauth.RebuildRead},
		{"POST", Base, studioauth.RebuildNow},
		{"POST", Base + "/test", studioauth.RebuildDeploy},
		{"POST", Base + "/resume", studioauth.RebuildDeploy},
		{"POST", Base + "/" + id + "/deployed", studioauth.RebuildServiceOnly},
	}
	for _, c := range calls {
		a.needs = nil
		a.call(c.method, c.path, `{"version":"v1"}`)
		if len(a.needs) != 1 || a.needs[0] != c.need {
			t.Errorf("%s %s asked for %v, want %v", c.method, c.path, a.needs, c.need)
		}
	}
}

func TestARefusedCallNeverReachesTheHandler(t *testing.T) {
	a := newAPIRig(t)
	a.deny[studioauth.RebuildNow] = true
	code, _ := a.call("POST", Base, `{}`)
	if code != http.StatusForbidden || a.rows(StatusPending) != 0 {
		t.Errorf("status %d, pending rows %d", code, a.rows(StatusPending))
	}
}

func TestListAnswersTheStateAndTheRowsInTheContractShape(t *testing.T) {
	a := newAPIRig(t)
	a.manifest.Limits = limits(60)
	a.fold(posts(2))
	code, body := a.call("GET", Base+"?limit=10", "")
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	var data struct {
		State struct {
			Target       map[string]string `json:"target"`
			Watching     []string          `json:"watching"`
			Paused       bool              `json:"paused"`
			LimitPerHour int               `json:"limitPerHour"`
		} `json:"state"`
		Rebuilds []map[string]json.RawMessage `json:"rebuilds"`
	}
	if err := json.Unmarshal(body["data"], &data); err != nil {
		t.Fatal(err)
	}
	if data.State.Target["kind"] != "github" || data.State.Target["repo"] != "acme/site" || len(data.State.Target) != 2 {
		t.Errorf("target = %v", data.State.Target)
	}
	if strings.Join(data.State.Watching, ",") != "Author,Post" || data.State.Paused || data.State.LimitPerHour != 60 {
		t.Errorf("state = %+v", data.State)
	}
	want := []string{"id", "status", "reason", "sites", "changes", "scheduled", "firstChangeAt", "lastChangeAt", "heldUntil", "attempts",
		"sentAt", "targetStatus", "error", "deploymentVersion", "deployedAt", "requestedBy", "createdAt"}
	if len(data.Rebuilds) != 1 || len(data.Rebuilds[0]) != len(want) {
		t.Fatalf("rows = %+v", data.Rebuilds)
	}
	for _, k := range want {
		if _, ok := data.Rebuilds[0][k]; !ok {
			t.Errorf("row has no %q", k)
		}
	}
}

func TestListRefusesALimitOutsideOneTo200(t *testing.T) {
	a := newAPIRig(t)
	for _, q := range []string{"0", "201", "x"} {
		if code, _ := a.call("GET", Base+"?limit="+q, ""); code != 400 {
			t.Errorf("limit %s answered %d", q, code)
		}
	}
}

func TestGetAnswers404ForAnUnknownOrMalformedID(t *testing.T) {
	a := newAPIRig(t)
	for _, id := range []string{"0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77", "not-a-uuid"} {
		code, body := a.call("GET", Base+"/"+id, "")
		if code != 404 || errorCode(body) != "not_found" {
			t.Errorf("%s: %d %v", id, code, body)
		}
	}
}

func TestRebuildNowAnswers202WithAManualRowAndRecordsWho(t *testing.T) {
	a := newAPIRig(t)
	code, body := a.call("POST", Base, `{}`)
	var row Row
	_ = json.Unmarshal(body["data"], &row)
	if code != 202 || row.Status != StatusPending || row.RequestedBy == nil || *row.RequestedBy != "user-3" {
		t.Errorf("status %d row %+v", code, row)
	}
	if !a.row(`id = $1::uuid`, row.ID).Manual {
		t.Error("the row is not manual")
	}
}

func TestRebuildNowAndTestAnswer409WithNoTarget(t *testing.T) {
	a := newAPIRig(t)
	a.manifest.SiteRebuildTarget = nil
	for _, path := range []string{Base, Base + "/test"} {
		code, body := a.call("POST", path, `{}`)
		if code != 409 || errorCode(body) != "no_target" {
			t.Errorf("%s: %d %v", path, code, body)
		}
	}
}

func TestTestSendsOnceAndStoresNothing(t *testing.T) {
	a := newAPIRig(t)
	a.sender.answer(outbound.Result{Outcome: outbound.Delivered, Status: 204})
	code, body := a.call("POST", Base+"/test", `{}`)
	var got struct {
		Outcome string `json:"outcome"`
		Status  int    `json:"status"`
	}
	_ = json.Unmarshal(body["data"], &got)
	if code != 200 || got.Outcome != "delivered" || got.Status != 204 {
		t.Errorf("status %d body %+v", code, got)
	}
	sent := a.sender.sent()
	var payload Payload
	_ = json.Unmarshal(sent[0].Body, &payload)
	if len(sent) != 1 || payload.Reason != "test" {
		t.Errorf("deliveries = %+v", sent)
	}
	var n int
	_ = a.pool.QueryRow(context.Background(), `select count(*) from integrations.site_rebuilds`).Scan(&n)
	if n != 0 {
		t.Errorf("a test stored %d rows", n)
	}
}

func TestTestAnswersTheTargetsOutcomeOr502WhenItNeverAnswered(t *testing.T) {
	a := newAPIRig(t)
	a.sender.answer(outbound.Result{Outcome: outbound.Final, Status: 401})
	code, body := a.call("POST", Base+"/test", `{}`)
	var got struct{ Outcome string }
	_ = json.Unmarshal(body["data"], &got)
	if code != 200 || got.Outcome != "final" {
		t.Errorf("a 401 from the target: %d %v", code, body)
	}
	a.sender.answer(outbound.Result{Outcome: outbound.Retry, Reason: "no route to host"})
	code, body = a.call("POST", Base+"/test", `{}`)
	if code != 502 || errorCode(body) != "target_unreachable" {
		t.Errorf("no answer: %d %v", code, body)
	}
}

func TestResumeClearsThePause(t *testing.T) {
	a := newAPIRig(t)
	if _, err := a.pool.Exec(context.Background(), `insert into integrations.site_rebuild_state (id, paused_at, consecutive_failures) values (true, now(), 5)`); err != nil {
		t.Fatal(err)
	}
	code, body := a.call("POST", Base+"/resume", `{}`)
	state, _ := a.store.LoadState(context.Background())
	if code != 200 || string(body["data"]) != `{"paused":false}` || state.PausedAt != nil || state.ConsecutiveFailures != 0 {
		t.Errorf("%d %s %+v", code, body["data"], state)
	}
}

func TestDeployedFollowsTheContractForItsErrorsAndIsIdempotent(t *testing.T) {
	a := newAPIRig(t)
	a.fold(posts(1))
	pending := a.row(`status = 'pending'`).ID
	if code, body := a.call("POST", Base+"/"+pending+"/deployed", `{"version":"v1"}`); code != 409 || errorCode(body) != "not_sent" {
		t.Errorf("an unsent row: %d %v", code, body)
	}
	if code, _ := a.call("POST", Base+"/0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77/deployed", `{"version":"v1"}`); code != 404 {
		t.Errorf("an unknown row: %d", code)
	}
	a.advance(Quiet)
	a.step()
	sent := a.sender.sent()[0].ID
	if code, _ := a.call("POST", Base+"/"+sent+"/deployed", `{}`); code != 400 {
		t.Errorf("no version: %d", code)
	}
	for i := 0; i < 2; i++ {
		code, body := a.call("POST", Base+"/"+sent+"/deployed", `{"version":"v12"}`)
		var row Row
		_ = json.Unmarshal(body["data"], &row)
		if code != 200 || row.Status != StatusDeployed || *row.DeploymentVersion != "v12" {
			t.Errorf("call %d: %d %+v", i, code, row)
		}
	}
}

func TestEveryRouteAnswers503WhileTheTablesAreNotOpen(t *testing.T) {
	svc := New(Deps{Now: func() time.Time { return time.Now() }})
	h := svc.Handler(func(http.ResponseWriter, *http.Request, studioauth.SiteRebuildNeed) (string, bool) { return "u", true })
	for _, c := range [][2]string{{"GET", Base}, {"POST", Base}, {"POST", Base + "/test"}, {"POST", Base + "/resume"}, {"GET", Base + "/0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77"}} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c[0], c[1], strings.NewReader(`{}`)))
		var body map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != 503 || body["error"] != "rebuilds_unavailable" {
			t.Errorf("%s %s: %d %v", c[0], c[1], rec.Code, body)
		}
	}
}

// The site syncer reports every pointer that carries a rebuild id, including one this server never
// stored a row for, so an unknown or never-sent id is left alone and nothing panics.
func TestMarkDeployedIgnoresAnIDItHasNoRowFor(t *testing.T) {
	a := newAPIRig(t)
	a.svc.MarkDeployed(context.Background(), "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77", "v1")
	a.svc.MarkDeployed(context.Background(), "not-a-uuid", "v1")
	New(Deps{}).MarkDeployed(context.Background(), "x", "v1")
}

func TestListShowsAWebhookTargetsHostAndNeverItsURL(t *testing.T) {
	secretPath := "/build/hook-secret-1234"
	a := newAPIRig(t)
	a.manifest.SiteRebuildTarget = &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URL: "https://api.netlify.com" + secretPath + "?trigger=x", Secret: &proxy.EnvRef{Env: "HOOK"}}
	raw := a.listBody(t)
	if !strings.Contains(raw, `"host":"api.netlify.com"`) || strings.Contains(raw, "hook-secret-1234") || strings.Contains(raw, "trigger=x") {
		t.Errorf("literal URL: %s", raw)
	}
}

func TestListShowsAnEnvURLAsItsVariableNameAndTheResolvedHostOnly(t *testing.T) {
	a := newAPIRig(t)
	a.manifest.SiteRebuildTarget = &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URLEnv: &proxy.EnvRef{Env: "BUILD_HOOK"}, Secret: &proxy.EnvRef{Env: "HOOK"}}
	unset := a.listBody(t)
	if !strings.Contains(unset, `"urlEnv":"BUILD_HOOK"`) || strings.Contains(unset, `"host"`) {
		t.Errorf("unset: %s", unset)
	}
	t.Setenv("SUPATYPE_INTEGRATION_BUILD_HOOK", "https://api.vercel.com/v1/integrations/deploy/prj_1/secretpart")
	set := a.listBody(t)
	if !strings.Contains(set, `"host":"api.vercel.com"`) || !strings.Contains(set, `"urlEnv":"BUILD_HOOK"`) || strings.Contains(set, "secretpart") || strings.Contains(set, "prj_1") {
		t.Errorf("set: %s", set)
	}
}

func (a *apiRig) listBody(t *testing.T) string {
	t.Helper()
	req := httptest.NewRequest("GET", Base, nil)
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	return rec.Body.String()
}
