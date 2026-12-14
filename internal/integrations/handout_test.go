package integrations

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
)

type fixedSecrets map[string]string

func (f fixedSecrets) Lookup(name string) (string, bool) { v, ok := f[name]; return v, ok && v != "" }

// readyWithHandout is a ready service whose manager serves one static integration, so the route can
// be tried without a database.
func readyWithHandout(t *testing.T) *Service {
	t.Helper()
	s := newTestService(t, Deps{})
	set := func() *spec.Set {
		return &spec.Set{Integrations: map[string]spec.Integration{"fixed": {
			Name: "fixed",
			Connection: &spec.Connection{
				Obtain: "static", Key: &spec.SecretRef{Env: []string{"FIXED_KEY"}},
				BaseURL: "https://api.example.test", Apply: spec.Apply{Header: "X-Token", Format: "{key}"},
			},
		}}}
	}
	s.manager = connections.NewManager(nil, s.deps.Cipher, set, fixedSecrets{"FIXED_KEY": "static_example_value"})
	s.pacer = pacing.NewClient(s.manager, set, nil)
	s.setState(Ready, "")
	return s
}

func TestTheHandoutRouteServesAKeyToTheServiceRole(t *testing.T) {
	s := readyWithHandout(t)
	s.pacer.Budgets().Record("fixed", "", pacing.Reading{Remaining: 12, UpdatedAt: time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)})
	req := httptest.NewRequest(http.MethodPost, "/integrations/v1/connections/fixed/key", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+testKey)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var got struct {
		Key    string `json:"key"`
		Budget struct {
			Remaining float64 `json:"remaining"`
		} `json:"budget"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
	if got.Key != "static_example_value" || got.Budget.Remaining != 12 {
		t.Errorf("body = %+v", got)
	}
}

func TestTheHandoutRouteRefusesACallerWithoutTheKeyEvenWhenReady(t *testing.T) {
	s := readyWithHandout(t)
	code, body, _ := call(t, s, http.MethodPost, handoutPath, false)
	if code != http.StatusUnauthorized || body.Code != "service_role_required" {
		t.Errorf("answer = %d %+v", code, body)
	}
}

func TestTheHandoutRouteAnswers503WhenNoManagerIsBuilt(t *testing.T) {
	s := newTestService(t, Deps{})
	s.setState(Ready, "")
	code, body, _ := call(t, s, http.MethodPost, handoutPath, true)
	if code != http.StatusServiceUnavailable || body.Code != "integrations_unavailable" {
		t.Errorf("answer = %d %+v", code, body)
	}
}
