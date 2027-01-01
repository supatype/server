package gateway

import (
	"net/http"
	"testing"
)

// The admin API asks for the service role key behind the real router in dev mode too.
func TestTheAdminAPINeedsTheKeyInDevMode(t *testing.T) {
	r := newRig(t, "dev")
	for _, target := range []struct{ method, path string }{
		{http.MethodGet, "/admin/v1/config/rest"},
		{http.MethodPatch, "/admin/v1/config/rest"},
		{http.MethodPost, "/admin/v1/database/credentials/first-view"},
		{http.MethodGet, "/admin/v1/database/connection"},
		{http.MethodGet, "/admin/v1/cache"},
	} {
		if rec := r.do(target.method, target.path, nil); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s without a key: status = %d, want 403", target.method, target.path, rec.Code)
		}
	}
	if rec := r.do(http.MethodGet, "/admin/v1/database/connection", asServiceRole); rec.Code == http.StatusForbidden {
		t.Errorf("GET connection with the key: status = %d, body %s", rec.Code, rec.Body.String())
	}
}

// Studio holds no key in the browser: its proxy sets it for an admin's session.
func TestStudioReachesTheAdminAPIInDevModeThroughItsProxy(t *testing.T) {
	r := newRig(t, "dev")
	rec := r.do(http.MethodGet, "/studio/proxy/admin/v1/database/connection", asStudioAdmin(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s, want 200", rec.Code, rec.Body.String())
	}
}
