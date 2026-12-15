package sync

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
)

type fakeScheduler struct {
	calls []string
	n     int
	err   error
}

func (f *fakeScheduler) ScheduleFirstCopy(_ context.Context, integration, tenant string) (int, error) {
	f.calls = append(f.calls, integration+"/"+tenant)
	return f.n, f.err
}

type fakeRetrier struct {
	calls []string
	n     int64
	err   error
}

func (f *fakeRetrier) RetryFailedCopies(_ context.Context, integration, tenant string) (int64, error) {
	f.calls = append(f.calls, integration+"/"+tenant)
	return f.n, f.err
}

func copyRouteSet() func() *spec.Set {
	set := &spec.Set{Integrations: map[string]spec.Integration{
		"fixed":  {Name: "fixed", TenantPattern: "[a-z]+-[0-9]+", Connection: &spec.Connection{Obtain: "static"}},
		"signed": {Name: "signed", Connection: &spec.Connection{Obtain: "token-exchange"}},
		"bare":   {Name: "bare"},
	}}
	return func() *spec.Set { return set }
}

func post(h http.Handler, path, body string, authed bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if authed {
		req.Header.Set("Authorization", "Bearer "+replayKey)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func firstCopy(f *fakeScheduler) http.Handler {
	return FirstCopyHandler(f, copyRouteSet(), func() string { return replayKey })
}

func retryCopies(f *fakeRetrier) http.Handler {
	return RetryCopiesHandler(f, copyRouteSet(), func() string { return replayKey })
}

func TestFirstCopyIsScheduledForAStaticKeyIntegration(t *testing.T) {
	f := &fakeScheduler{n: 2}
	rec := post(firstCopy(f), "/integrations/v1/first-copy", `{"integration":"fixed","tenant":"acme-7"}`, true)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"scheduled":2}` {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
	if len(f.calls) != 1 || f.calls[0] != "fixed/acme-7" {
		t.Errorf("calls = %v", f.calls)
	}
}

func TestFirstCopyRefusesWhatItCannotStart(t *testing.T) {
	cases := map[string]struct {
		body   string
		status int
		code   string
		authed bool
	}{
		"not static key":      {`{"integration":"signed","tenant":"acme-7"}`, 400, "not_static_key", true},
		"no connection":       {`{"integration":"bare","tenant":"acme-7"}`, 400, "not_static_key", true},
		"unknown integration": {`{"integration":"nope","tenant":"acme-7"}`, 404, "integration_not_found", true},
		"no tenant":           {`{"integration":"fixed"}`, 400, "invalid_tenant", true},
		"tenant off pattern":  {`{"integration":"fixed","tenant":"ACME"}`, 400, "invalid_tenant", true},
		"not json":            {`nope`, 400, "invalid_request", true},
		"unknown field":       {`{"integration":"fixed","tenant":"acme-7","x":1}`, 400, "invalid_request", true},
		"no integration":      {`{"tenant":"acme-7"}`, 400, "invalid_request", true},
		"no service role":     {`{"integration":"fixed","tenant":"acme-7"}`, 401, "service_role_required", false},
	}
	for name, tc := range cases {
		f := &fakeScheduler{}
		rec := post(firstCopy(f), "/integrations/v1/first-copy", tc.body, tc.authed)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.code) {
			t.Errorf("%s: answer = %d %s", name, rec.Code, rec.Body.String())
		}
		if len(f.calls) != 0 {
			t.Errorf("%s: a copy was scheduled: %v", name, f.calls)
		}
	}
}

func TestFirstCopyAnswers500WhenSchedulingFails(t *testing.T) {
	f := &fakeScheduler{err: errors.New("down")}
	rec := post(firstCopy(f), "/integrations/v1/first-copy", `{"integration":"fixed","tenant":"acme-7"}`, true)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "first_copy_failed") || strings.Contains(rec.Body.String(), "down") {
		t.Errorf("answer = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRetryPutsFailedCopiesBackAndSaysHowMany(t *testing.T) {
	f := &fakeRetrier{n: 3}
	rec := post(retryCopies(f), "/integrations/v1/first-copy/retry", `{"integration":"fixed"}`, true)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"retried":3}` {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
	post(retryCopies(f), "/integrations/v1/first-copy/retry", `{"integration":"signed","tenant":"t1"}`, true)
	if len(f.calls) != 2 || f.calls[0] != "fixed/" || f.calls[1] != "signed/t1" {
		t.Errorf("calls = %v: a missing tenant means every tenant, a named one only that one", f.calls)
	}
}

func TestRetryRefusesWhatItCannotRetry(t *testing.T) {
	cases := map[string]struct {
		body   string
		status int
		code   string
		authed bool
	}{
		"unknown integration": {`{"integration":"nope"}`, 404, "integration_not_found", true},
		"no integration":      {`{}`, 400, "invalid_request", true},
		"no service role":     {`{"integration":"fixed"}`, 401, "service_role_required", false},
	}
	for name, tc := range cases {
		f := &fakeRetrier{}
		rec := post(retryCopies(f), "/integrations/v1/first-copy/retry", tc.body, tc.authed)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.code) || len(f.calls) != 0 {
			t.Errorf("%s: answer = %d %s, calls %v", name, rec.Code, rec.Body.String(), f.calls)
		}
	}
}

func TestRetryAnswers500WhenTheStoreFails(t *testing.T) {
	f := &fakeRetrier{err: errors.New("down")}
	rec := post(retryCopies(f), "/integrations/v1/first-copy/retry", `{"integration":"fixed"}`, true)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "retry_failed") {
		t.Errorf("answer = %d %s", rec.Code, rec.Body.String())
	}
}

func TestScheduleFirstCopyReturnsTheStoreFailureAndTheModelCount(t *testing.T) {
	rg := ordersRig(listSource())
	n, err := rg.r.ScheduleFirstCopy(context.Background(), "acme", testTenant)
	if err != nil || n != 1 {
		t.Fatalf("ScheduleFirstCopy = %d, %v", n, err)
	}
	rg.st.ensureErr = errors.New("table locked")
	if _, err := rg.r.ScheduleFirstCopy(context.Background(), "acme", testTenant); err == nil {
		t.Error("the failure was swallowed")
	}
}
