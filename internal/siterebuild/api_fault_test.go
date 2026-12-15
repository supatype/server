package siterebuild

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/outbound"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

const knownID = "0f9c2c1e-6a1b-4f43-9d1e-2b6f3c1d8a77"

// call serves one request on the rig's routes with every caller admitted.
func (r *faultRig) call(method, path, body string) (int, map[string]json.RawMessage) {
	h := r.svc.Handler(func(http.ResponseWriter, *http.Request, studioauth.SiteRebuildNeed) (string, bool) {
		return "user-3", true
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	var out map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func foundRow(status string) rule {
	return rule{match: "id = $1::uuid", present: true, fill: func(d []any) {
		*d[0].(*string) = knownID
		*d[1].(*string) = status
	}}
}

func TestAnUnknownRouteAnswers404InTheErrorShape(t *testing.T) {
	code, body := newFaultRig(t, githubManifest()).call("GET", "/admin/site-rebuilds/x/y/z", "")
	if code != 404 || errorCode(body) != "not_found" {
		t.Errorf("%d %v", code, body)
	}
}

func TestListFailsWith500WhenItsRowsOrItsStateCannotBeRead(t *testing.T) {
	for _, fail := range []string{"order by created_at", "select folded_through_lsn::text, consecutive"} {
		code, body := newFaultRig(t, githubManifest(), rule{match: fail, err: errBoom}).call("GET", Base, "")
		if code != 500 || errorCode(body) != "internal_error" {
			t.Errorf("%s: %d %v", fail, code, body)
		}
	}
}

func TestListRefusesABadLimitAndAnswersTheStateWhenAllIsWell(t *testing.T) {
	r := newFaultRig(t, githubManifest())
	for _, q := range []string{"0", "201", "x"} {
		if code, body := r.call("GET", Base+"?limit="+q, ""); code != 400 || errorCode(body) != "validation_error" {
			t.Errorf("limit %s: %d %v", q, code, body)
		}
	}
	code, body := r.call("GET", Base+"?limit=7", "")
	var data listView
	if err := json.Unmarshal(body["data"], &data); err != nil || code != 200 || strings.Join(data.State.Watching, ",") != "Author,Post" || data.State.Target.Repo != "acme/site" {
		t.Errorf("%d %s %v", code, body["data"], err)
	}
}

func TestGetAnswersTheRowOr404Or500(t *testing.T) {
	cases := []struct {
		name, id string
		rule     rule
		want     int
	}{
		{"found", knownID, foundRow(StatusSent), 200},
		{"unknown", knownID, rule{}, 404},
		{"malformed", "not-a-uuid", rule{}, 404},
		{"unreadable", knownID, rule{match: "id = $1::uuid", err: errBoom}, 500},
	}
	for _, c := range cases {
		code, _ := newFaultRig(t, githubManifest(), c.rule).call("GET", Base+"/"+c.id, "")
		if code != c.want {
			t.Errorf("%s: %d, want %d", c.name, code, c.want)
		}
	}
}

func TestRebuildNowNeedsATargetAndOpensAManualRow(t *testing.T) {
	none := githubManifest()
	none.SiteRebuildTarget = nil
	code, body := newFaultRig(t, none).call("POST", Base, "")
	if code != 409 || errorCode(body) != "no_target" {
		t.Errorf("no target: %d %v", code, body)
	}
	r := newFaultRig(t, githubManifest(), dueRow(), foundRow(StatusPending))
	if code, _ := r.call("POST", Base, ""); code != 202 || !r.db.saw("set manual = true") {
		t.Errorf("manual request: %d", code)
	}
	broken := newFaultRig(t, githubManifest(), rule{match: "set manual = true", err: errBoom}, dueRow())
	if code, body := broken.call("POST", Base, ""); code != 500 || errorCode(body) != "internal_error" {
		t.Errorf("manual request that fails: %d %v", code, body)
	}
}

func TestResumeClearsThePauseOr500(t *testing.T) {
	r := newFaultRig(t, githubManifest())
	if code, body := r.call("POST", Base+"/resume", ""); code != 200 || !strings.Contains(string(body["data"]), `"paused":false`) || !r.db.saw("paused_at = null") {
		t.Errorf("resume: %d %v", code, body)
	}
	broken := newFaultRig(t, githubManifest(), rule{match: "paused_at = null", err: errBoom})
	if code, body := broken.call("POST", Base+"/resume", ""); code != 500 || errorCode(body) != "internal_error" {
		t.Errorf("resume that fails: %d %v", code, body)
	}
}

func TestTheTestRouteSendsOnceAndNeverStoresARow(t *testing.T) {
	none := githubManifest()
	none.SiteRebuildTarget = nil
	if code, body := newFaultRig(t, none).call("POST", Base+"/test", ""); code != 409 || errorCode(body) != "no_target" {
		t.Errorf("no target: %d %v", code, body)
	}
	r := newFaultRig(t, githubManifest())
	r.sender.answer(outbound.Result{Outcome: outbound.Final, Status: 404})
	code, body := r.call("POST", Base+"/test", "")
	var view testView
	_ = json.Unmarshal(body["data"], &view)
	if code != 200 || view.Status != 404 || view.Outcome != outbound.Final || len(r.sender.sent()) != 1 || r.db.saw("insert into integrations.site_rebuilds") {
		t.Errorf("test route: %d %v sent %d", code, body, len(r.sender.sent()))
	}
	silent := newFaultRig(t, githubManifest())
	silent.sender.answer(outbound.Result{Outcome: outbound.Retry, Reason: "timed out"})
	if code, body := silent.call("POST", Base+"/test", ""); code != 502 || errorCode(body) != "target_unreachable" {
		t.Errorf("a target that never answered: %d %v", code, body)
	}
}

func TestDeployedFollowsTheContractForItsBodyItsRowAndItsErrors(t *testing.T) {
	path := Base + "/" + knownID + "/deployed"
	for _, bad := range []string{``, `{`, `{}`, `{"version":""}`} {
		if code, body := newFaultRig(t, githubManifest(), foundRow(StatusSent)).call("POST", path, bad); code != 400 || errorCode(body) != "validation_error" {
			t.Errorf("body %q: %d %v", bad, code, body)
		}
	}
	if code, _ := newFaultRig(t, githubManifest()).call("POST", Base+"/not-a-uuid/deployed", `{"version":"v1"}`); code != 404 {
		t.Errorf("malformed id: %d", code)
	}
	if code, body := newFaultRig(t, githubManifest(), foundRow(StatusPending)).call("POST", path, `{"version":"v1"}`); code != 409 || errorCode(body) != "not_sent" {
		t.Errorf("a row never sent: %d %v", code, body)
	}
	r := newFaultRig(t, githubManifest(), foundRow(StatusSent))
	if code, _ := r.call("POST", path, `{"version":"v1"}`); code != 200 || !r.db.saw("set status = 'deployed'") {
		t.Errorf("a sent row takes the version: %d", code)
	}
	broken := newFaultRig(t, githubManifest(), rule{match: "set status = 'deployed'", err: errBoom}, foundRow(StatusSent))
	if code, body := broken.call("POST", path, `{"version":"v1"}`); code != 500 || errorCode(body) != "internal_error" {
		t.Errorf("an update that fails: %d %v", code, body)
	}
}

func TestEveryRouteBehindAMissingStoreGivesTheReasonItIsOff(t *testing.T) {
	svc := New(Deps{})
	svc.off("no database DSN")
	h := svc.Handler(func(http.ResponseWriter, *http.Request, studioauth.SiteRebuildNeed) (string, bool) { return "u", true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", Base+"/"+knownID+"/deployed", strings.NewReader(`{"version":"v"}`)))
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "no database DSN") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func TestATargetIsShownByKindAndHostNeverByItsAddress(t *testing.T) {
	hook := &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URL: "https://api.netlify.com/build/hook-secret?trigger=x"}
	if v := viewOfTarget(hook); v.Host != "api.netlify.com" || v.URLEnv != "" || v.Repo != "" {
		t.Errorf("literal URL: %+v", v)
	}
	env := &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URLEnv: &proxy.EnvRef{Env: "NOT_SET_ANYWHERE_X"}}
	if v := viewOfTarget(env); v.Host != "" || v.URLEnv != "NOT_SET_ANYWHERE_X" {
		t.Errorf("unset variable: %+v", v)
	}
	garbled := &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URL: "http://[::1"}
	if v := viewOfTarget(garbled); v.Host != "" {
		t.Errorf("an address that does not parse shows no host: %+v", v)
	}
	if v := viewOfTarget(&proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildGitHub, Repo: "acme/site"}); v.Repo != "acme/site" || v.Host != "" {
		t.Errorf("github: %+v", v)
	}
}
