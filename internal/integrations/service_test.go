package integrations

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/proxy"
)

const testKey = "service-role-key-for-tests-only-0123456789"

func newTestService(t *testing.T, deps Deps) *Service {
	t.Helper()
	deps.ServiceRoleKey = func() string { return testKey }
	s := New(deps)
	logger, _ := logtest.NewNullLogger()
	s.log = logrus.NewEntry(logger)
	return s
}

type answer struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func call(t *testing.T, s *Service, method, path string, bearer bool) (int, answer, http.Header) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader("{}"))
	if bearer {
		req.Header.Set("Authorization", "Bearer "+testKey)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var body answer
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s %s answered a body that is not the error shape: %q", method, path, rec.Body.String())
	}
	return rec.Code, body, rec.Header()
}

const handoutPath = "/integrations/v1/connections/acme/key"

// Every route of section 4 that F0 owns, and whether it needs the service role.
var stubRoutes = []struct {
	path        string
	serviceRole bool
}{
	{handoutPath, true},
	{"/integrations/v1/events/replay", true},
	{"/erasure/v1/subject", true},
	{"/erasure/v1/tenant", true},
}

func TestEveryStubRouteAnswers501WhenReady(t *testing.T) {
	s := newTestService(t, Deps{})
	s.setState(Ready, "")
	for _, r := range stubRoutes {
		if r.path == handoutPath {
			continue // built by S5, tested in handout_test.go
		}
		if strings.HasPrefix(r.path, "/erasure/") {
			continue // built by S10: see erasure_routes_test.go
		}
		code, body, _ := call(t, s, http.MethodPost, r.path, r.serviceRole)
		if code != http.StatusNotImplemented || body.Code != "not_implemented" || body.Message == "" {
			t.Errorf("POST %s = %d %+v, want 501 not_implemented", r.path, code, body)
		}
	}
}

func TestTheServiceRoleRoutesRefuseACallerWithoutTheKey(t *testing.T) {
	s := newTestService(t, Deps{})
	s.setState(Ready, "")
	for _, r := range stubRoutes {
		if !r.serviceRole {
			continue
		}
		code, body, _ := call(t, s, http.MethodPost, r.path, false)
		if code != http.StatusUnauthorized || body.Code != "service_role_required" {
			t.Errorf("POST %s without the key = %d %+v, want 401 service_role_required", r.path, code, body)
		}
	}
	// An empty configured key must never match an empty bearer.
	s.deps.ServiceRoleKey = func() string { return "" }
	req := httptest.NewRequest(http.MethodPost, "/erasure/v1/subject", nil)
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("an unset service key admitted a request: %d", rec.Code)
	}
}

func TestTheEventsRouteNeedsNoServiceRole(t *testing.T) {
	s := newTestService(t, Deps{})
	s.setState(Ready, "")
	if code, _, _ := call(t, s, http.MethodPost, "/events/v1/acme", false); code == http.StatusUnauthorized {
		t.Error("the events route demanded the service role key; it is authenticated by signature")
	}
}

func TestEveryRouteAnswers503WhileTheFeatureIsOff(t *testing.T) {
	for _, state := range []Availability{Starting, Unavailable} {
		s := newTestService(t, Deps{})
		s.setState(state, "the schema is missing")
		for _, r := range stubRoutes {
			// Without the key too: the answer about availability comes first, and a platform
			// retries on 503.
			code, body, hdr := call(t, s, http.MethodPost, r.path, false)
			if code != http.StatusServiceUnavailable || body.Code != "integrations_unavailable" || hdr.Get("Retry-After") == "" {
				t.Errorf("state %d POST %s = %d %+v", state, r.path, code, body)
			}
		}
	}
}

func TestErrorsUseTheServersCodeAndMessageShape(t *testing.T) {
	s := newTestService(t, Deps{})
	s.setState(Unavailable, "off")
	req := httptest.NewRequest(http.MethodPost, "/events/v1/acme", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var raw map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("body is not a JSON object of strings: %q", rec.Body.String())
	}
	if len(raw) != 2 || raw["code"] != "integrations_unavailable" || raw["message"] == "" {
		t.Errorf("body = %v, want exactly code and message", raw)
	}
}

func TestTheReasonReachesTheCaller(t *testing.T) {
	s := newTestService(t, Deps{})
	s.setState(Unavailable, "schema \"integrations\" does not exist")
	_, body, _ := call(t, s, http.MethodPost, "/events/v1/acme", false)
	if !strings.Contains(body.Message, `schema "integrations" does not exist`) {
		t.Errorf("message = %q", body.Message)
	}
}

func TestAnUnknownRouteOrMethodIsAJSON404(t *testing.T) {
	s := newTestService(t, Deps{})
	s.setState(Ready, "")
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/events/v1/acme"},
		{http.MethodPost, "/events/v1/"},
		{http.MethodPost, "/erasure/v1/other"},
		{http.MethodPost, "/integrations/v1/nothing"},
	} {
		code, body, _ := call(t, s, c.method, c.path, true)
		if code != http.StatusNotFound || body.Code != "not_found" {
			t.Errorf("%s %s = %d %+v, want 404 not_found", c.method, c.path, code, body)
		}
	}
}

func TestPerTenantModeAndNoDSNTurnTheFeatureOffWithoutStoppingAnything(t *testing.T) {
	for name, deps := range map[string]Deps{
		"per-tenant": {PerTenant: true, DSN: "postgres://x"},
		"no dsn":     {},
	} {
		s := newTestService(t, deps)
		if s.prepare(context.Background()) {
			t.Errorf("%s: prepare reported ready", name)
		}
		state, reason := s.State()
		if state != Unavailable || reason == "" {
			t.Errorf("%s: state = %d, reason %q", name, state, reason)
		}
		if code, body, _ := call(t, s, http.MethodPost, "/events/v1/acme", false); code != http.StatusServiceUnavailable || body.Code != "integrations_unavailable" {
			t.Errorf("%s: route answered %d %+v", name, code, body)
		}
	}
}

func TestRetentionFallsBackToTheDefaultsForANonPositiveValue(t *testing.T) {
	s := newTestService(t, Deps{EventRetention: -1})
	if s.deps.EventRetention <= 0 || s.deps.FailedEventRetention <= 0 {
		t.Errorf("retention = %v, %v", s.deps.EventRetention, s.deps.FailedEventRetention)
	}
	if s.deps.EventRetention >= s.deps.FailedEventRetention {
		t.Error("handled events should be kept for less time than events that gave up")
	}
}

func TestSetReadsTheManifestEachTimeAndLogsAProblemOncePerContent(t *testing.T) {
	bad := spec.Integration{Name: "broken"}
	current := &proxy.RouteManifest{Integrations: map[string]spec.Integration{"broken": bad}}
	s := New(Deps{Manifest: func() *proxy.RouteManifest { return current }})
	logger, hook := logtest.NewNullLogger()
	s.log = logrus.NewEntry(logger)

	for i := 0; i < 3; i++ {
		if set := s.Set(); len(set.Integrations) != 0 {
			t.Fatalf("a broken integration was kept: %+v", set.Integrations)
		}
	}
	if n := len(hook.AllEntries()); n != 1 {
		t.Errorf("the same broken manifest logged %d times, want once", n)
	}

	current = &proxy.RouteManifest{Integrations: map[string]spec.Integration{"other": {Name: "wrong"}}}
	s.Set()
	if n := len(hook.AllEntries()); n != 2 {
		t.Errorf("a changed manifest logged %d entries in total, want 2", n)
	}
}

func TestSetIsBuiltOncePerManifest(t *testing.T) {
	first := &proxy.RouteManifest{Integrations: map[string]spec.Integration{"acme": {Name: "acme"}}}
	current := first
	s := newTestService(t, Deps{Manifest: func() *proxy.RouteManifest { return current }})

	built := s.Set()
	if again := s.Set(); again != built {
		t.Error("the same manifest was validated again")
	}
	if _, ok := built.Integration("acme"); !ok {
		t.Fatal("the definition is not in the set")
	}

	current = &proxy.RouteManifest{Integrations: map[string]spec.Integration{"beta": {Name: "beta"}}}
	next := s.Set()
	if next == built {
		t.Fatal("a new manifest reused the old set")
	}
	if _, ok := next.Integration("beta"); !ok {
		t.Error("the new manifest's definition is not in the set")
	}
}

func TestSetWithNoManifestIsEmpty(t *testing.T) {
	s := newTestService(t, Deps{})
	if set := s.Set(); set == nil || len(set.Integrations) != 0 {
		t.Errorf("set = %+v", set)
	}
}
