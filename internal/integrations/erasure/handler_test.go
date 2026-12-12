package erasure

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const handlerKey = "service-role-key-for-tests-only-0123456789"

func serve(t *testing.T, h http.Handler, path, body string, authed bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if authed {
		req.Header.Set("Authorization", "Bearer "+handlerKey)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body is not a JSON object: %q", rec.Body.String())
	}
	return out
}

func subjectHandler() (http.Handler, *fakeDB) {
	db := subjectDB()
	e, _ := newTestEraser(db, accountRules())
	return Handler(e, func() string { return handlerKey }), db
}

func TestTheSubjectRouteAnswersCountsPerTable(t *testing.T) {
	h, _ := subjectHandler()
	rec := serve(t, h, "/erasure/v1/subject", `{"tenant":"account.test","subject":"1234"}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	got := decodeMap(t, rec)
	if len(got) != 1 {
		t.Errorf("body = %v, want only tables on the subject route", got)
	}
	tables, _ := got["tables"].([]any)
	if len(tables) != 2 {
		t.Fatalf("tables = %v", got["tables"])
	}
	first, _ := tables[0].(map[string]any)
	if first["table"] != "customers" || first["rows"] != float64(3) {
		t.Errorf("first table = %v", first)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
}

func TestTheTenantRouteAnswersTablesEventsAndConnection(t *testing.T) {
	e, _ := newTestEraser(tenantDB(), tenantRules())
	h := Handler(e, func() string { return handlerKey })
	rec := serve(t, h, "/erasure/v1/tenant", `{"tenant":"account.test","integration":"acme"}`, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	got := decodeMap(t, rec)
	if got["events"] != float64(4) || got["connection"] != true {
		t.Errorf("body = %v, want events 4 and connection true", got)
	}
	if tables, _ := got["tables"].([]any); len(tables) != 2 {
		t.Errorf("tables = %v", got["tables"])
	}
}

func TestTheTenantRouteWithNothingToEraseAnswersAnEmptyListNotNull(t *testing.T) {
	e, _ := newTestEraser(tenantDB(), nil)
	h := Handler(e, func() string { return handlerKey })
	rec := serve(t, h, "/erasure/v1/tenant", `{"tenant":"account.test"}`, true)
	if !strings.Contains(rec.Body.String(), `"tables":[]`) {
		t.Errorf("body = %s, want an empty list", rec.Body)
	}
}

func TestTheRoutesNeedTheServiceRoleKey(t *testing.T) {
	h, db := subjectHandler()
	for _, path := range []string{"/erasure/v1/subject", "/erasure/v1/tenant"} {
		rec := serve(t, h, path, `{"tenant":"t","subject":"s"}`, false)
		got := decodeMap(t, rec)
		if rec.Code != http.StatusUnauthorized || got["code"] != "service_role_required" || got["message"] == "" {
			t.Errorf("%s: %d %v", path, rec.Code, got)
		}
	}
	if len(db.txs) != 0 {
		t.Error("an unauthorised call reached the database")
	}
	e, _ := newTestEraser(db, accountRules())
	for _, key := range []func() string{nil, func() string { return "" }} {
		rec := serve(t, Handler(e, key), "/erasure/v1/subject", `{"subject":"s"}`, true)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("an unset service key admitted a request: %d", rec.Code)
		}
	}
}

func TestBadRequestsAnswer400InvalidRequest(t *testing.T) {
	h, db := subjectHandler()
	cases := map[string][2]string{
		"not json":                 {"/erasure/v1/subject", `nope`},
		"an empty body":            {"/erasure/v1/subject", ``},
		"an unknown field":         {"/erasure/v1/subject", `{"subject":"s","table":"customers"}`},
		"a number for the subject": {"/erasure/v1/subject", `{"subject":1234}`},
		"no subject":               {"/erasure/v1/subject", `{"tenant":"t"}`},
		"no tenant":                {"/erasure/v1/tenant", `{"integration":"acme"}`},
		"a tenant erase unknown":   {"/erasure/v1/tenant", `{"tenant":"t","subject":"s"}`},
	}
	for name, c := range cases {
		rec := serve(t, h, c[0], c[1], true)
		got := decodeMap(t, rec)
		if rec.Code != http.StatusBadRequest || got["code"] != "invalid_request" || got["message"] == "" || len(got) != 2 {
			t.Errorf("%s: %d %v", name, rec.Code, got)
		}
	}
	if len(db.txs) != 0 {
		t.Error("a bad request reached the database")
	}
}

func TestAMissingDatabaseAnswers503(t *testing.T) {
	e := New(nil, nil, "")
	h := Handler(e, func() string { return handlerKey })
	for _, c := range [][2]string{{"/erasure/v1/subject", `{"subject":"s"}`}, {"/erasure/v1/tenant", `{"tenant":"t"}`}} {
		rec := serve(t, h, c[0], c[1], true)
		got := decodeMap(t, rec)
		if rec.Code != http.StatusServiceUnavailable || got["code"] != "integrations_unavailable" || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s: %d %v", c[0], rec.Code, got)
		}
	}
}

func TestAFailureAnswers500WithoutTheCauseAndLogsIt(t *testing.T) {
	db := subjectDB()
	db.script.exec = func(stmt) (int64, error) { return 0, errors.New("secret-detail from the database") }
	e, hook := newTestEraser(db, accountRules())
	h := Handler(e, func() string { return handlerKey })
	rec := serve(t, h, "/erasure/v1/subject", `{"tenant":"t","subject":"s"}`, true)
	got := decodeMap(t, rec)
	if rec.Code != http.StatusInternalServerError || got["code"] != "erasure_failed" {
		t.Fatalf("%d %v", rec.Code, got)
	}
	if strings.Contains(rec.Body.String(), "secret-detail") {
		t.Errorf("the cause leaked to the caller: %s", rec.Body)
	}
	entries := hook.AllEntries()
	if len(entries) != 1 || entries[0].Data["error"] == nil {
		t.Errorf("log entries = %v, want one carrying the cause", entries)
	}
}
