package integrations

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/proxy"
)

type recordingScheduler struct{ calls []string }

func (r *recordingScheduler) ScheduleFirstCopy(_ context.Context, integration, tenant string) (int, error) {
	r.calls = append(r.calls, integration+"/"+tenant)
	return 1, nil
}

func staticKeyManifest() func() *proxy.RouteManifest {
	m := &proxy.RouteManifest{Integrations: map[string]spec.Integration{"acme": {
		Name:       "acme",
		Connection: &spec.Connection{Obtain: "static", BaseURL: "https://api.example.test", Key: &spec.SecretRef{Env: []string{"ACME_KEY"}}},
	}}}
	return func() *proxy.RouteManifest { return m }
}

func postWithKey(t *testing.T, s *Service, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testKey)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestTheFirstCopyRouteSchedulesThroughTheSyncRunner(t *testing.T) {
	s := newTestService(t, Deps{Manifest: staticKeyManifest()})
	sched := &recordingScheduler{}
	s.scheduler = sched
	s.setState(Ready, "")
	rec := postWithKey(t, s, "/integrations/v1/first-copy", `{"integration":"acme","tenant":"t1"}`)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"scheduled":1}` {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
	if len(sched.calls) != 1 || sched.calls[0] != "acme/t1" {
		t.Errorf("calls = %v", sched.calls)
	}
}

func TestTheCopyRoutesAnswer503WhenWhatTheyNeedIsNotBuilt(t *testing.T) {
	s := newTestService(t, Deps{Manifest: staticKeyManifest()})
	s.setState(Ready, "")
	for _, path := range []string{"/integrations/v1/first-copy", "/integrations/v1/first-copy/retry"} {
		if code, body, _ := call(t, s, http.MethodPost, path, true); code != http.StatusServiceUnavailable || body.Code != "integrations_unavailable" {
			t.Errorf("POST %s = %d %+v", path, code, body)
		}
	}
}

func TestTheRetryRouteRefusesAnUnknownIntegrationOnceTheStoreIsOpen(t *testing.T) {
	s := newTestService(t, Deps{Manifest: staticKeyManifest()})
	s.setState(Ready, "")
	s.store = &store.Store{}
	rec := postWithKey(t, s, "/integrations/v1/first-copy/retry", `{"integration":"nope"}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("answer = %d %s", rec.Code, rec.Body.String())
	}
}
