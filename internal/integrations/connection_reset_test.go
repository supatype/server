package integrations

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/proxy"
)

func resetCall(t *testing.T, s *Service, path, body string, bearer bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if bearer {
		req.Header.Set("Authorization", "Bearer "+testKey)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestResetConnectionRequiresTheServiceRoleAndClearsThroughTheStore(t *testing.T) {
	s := newTestService(t, Deps{Manifest: staticKeyManifest()})
	s.setState(Ready, "")
	var gotIntegration, gotTenant string
	s.resetConn = func(_ context.Context, integration, tenant string) (bool, error) {
		gotIntegration, gotTenant = integration, tenant
		return true, nil
	}

	if rec := resetCall(t, s, "/integrations/v1/connections/acme/reset", `{"tenant":"t1"}`, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("without the service role = %d %s", rec.Code, rec.Body.String())
	}
	rec := resetCall(t, s, "/integrations/v1/connections/acme/reset", `{"tenant":"t1"}`, true)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"reset":true}` {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
	if gotIntegration != "acme" || gotTenant != "t1" {
		t.Errorf("reset called with %q and %q", gotIntegration, gotTenant)
	}
}

func TestResetConnectionReportsEveryRefusal(t *testing.T) {
	s := newTestService(t, Deps{Manifest: staticKeyManifest()})
	s.setState(Ready, "")
	s.resetConn = func(_ context.Context, _, _ string) (bool, error) { return false, nil }

	cases := []struct {
		name string
		path string
		body string
		code int
		want string
	}{
		{"unknown integration", "/integrations/v1/connections/nope/reset", `{"tenant":"t1"}`, http.StatusNotFound, "integration_not_found"},
		{"missing tenant", "/integrations/v1/connections/acme/reset", `{"tenant":" "}`, http.StatusBadRequest, "invalid_request"},
		{"bad json", "/integrations/v1/connections/acme/reset", `{`, http.StatusBadRequest, "invalid_request"},
		{"no connection", "/integrations/v1/connections/acme/reset", `{"tenant":"t1"}`, http.StatusNotFound, "no_connection"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := resetCall(t, s, tc.path, tc.body, true)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), `"code":"`+tc.want+`"`) {
				t.Errorf("answer = %d %s", rec.Code, rec.Body.String())
			}
		})
	}

	s.resetConn = func(_ context.Context, _, _ string) (bool, error) { return false, errors.New("disk") }
	rec := resetCall(t, s, "/integrations/v1/connections/acme/reset", `{"tenant":"t1"}`, true)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"code":"internal_error"`) {
		t.Errorf("store failure = %d %s", rec.Code, rec.Body.String())
	}
}

func TestResetConnectionRefusesABadTenantAndUnavailableRoute(t *testing.T) {
	base := staticKeyManifest()().Integrations["acme"]
	manifest := func() *proxy.RouteManifest {
		it := base
		it.TenantPattern = `[a-z]+[.]myshopify[.]com`
		return &proxy.RouteManifest{Integrations: map[string]spec.Integration{"acme": it}}
	}
	s := newTestService(t, Deps{Manifest: manifest})
	s.setState(Ready, "")
	s.resetConn = func(_ context.Context, _, _ string) (bool, error) { return true, nil }
	rec := resetCall(t, s, "/integrations/v1/connections/acme/reset", `{"tenant":"evil.example.com"}`, true)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"bad_tenant"`) {
		t.Errorf("bad tenant = %d %s", rec.Code, rec.Body.String())
	}

	off := newTestService(t, Deps{Manifest: manifest})
	off.setState(Ready, "")
	rec = resetCall(t, off, "/integrations/v1/connections/acme/reset", `{"tenant":"shop.myshopify.com"}`, true)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"integrations_unavailable"`) {
		t.Errorf("without a reset store = %d %s", rec.Code, rec.Body.String())
	}
}
