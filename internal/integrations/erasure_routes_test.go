package integrations

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/erasure"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/proxy"
)

// postBody sends body to path with the service role key and returns the status.
func postBody(t *testing.T, s *Service, path, body string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testKey)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestTheErasureRoutesAreNoLongerStubs(t *testing.T) {
	s := newTestService(t, Deps{})
	s.setState(Ready, "")
	for _, path := range []string{"/erasure/v1/subject", "/erasure/v1/tenant"} {
		// Ready but with no open database: the erasure handler answers, with 503 for the missing
		// database rather than 501 for a missing route.
		code, body, _ := call(t, s, http.MethodPost, path, true)
		if code == http.StatusNotImplemented {
			t.Errorf("POST %s still answers 501", path)
		}
		if code != http.StatusBadRequest || body.Code != "invalid_request" {
			t.Errorf("POST %s with an empty object = %d %+v, want 400 invalid_request", path, code, body)
		}
	}
}

func TestTheErasureRoutesAnswer503WithoutADatabaseOnceTheBodyIsValid(t *testing.T) {
	s := newTestService(t, Deps{})
	s.setState(Ready, "")
	for path, body := range map[string]string{
		"/erasure/v1/subject": `{"tenant":"t","subject":"s"}`,
		"/erasure/v1/tenant":  `{"tenant":"t"}`,
	} {
		rec := postBody(t, s, path, body)
		if rec != http.StatusServiceUnavailable {
			t.Errorf("POST %s = %d, want 503 while no database is open", path, rec)
		}
	}
}

func TestTheServiceHandsTheEventProcessorAnEraserOnTheCurrentManifest(t *testing.T) {
	manifest := &proxy.RouteManifest{Erasure: map[string]spec.Erasure{"customers": {Subject: "id", Personal: []string{"email"}}}}
	s := newTestService(t, Deps{Manifest: func() *proxy.RouteManifest { return manifest }, Schema: "workspace"})
	// No store yet: every call says so, which the processor retries.
	if _, err := s.Eraser().Subject(context.Background(), "t", "s"); !errors.Is(err, erasure.ErrUnavailable) {
		t.Errorf("err = %v, want erasure.ErrUnavailable", err)
	}
	err := s.Eraser().HandleTopic(context.Background(), "acme", spec.ErasureRule{RemoveConnection: true}, "t", nil)
	if !errors.Is(err, erasure.ErrUnavailable) {
		t.Errorf("err = %v, want erasure.ErrUnavailable", err)
	}
}
