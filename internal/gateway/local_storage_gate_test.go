package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

// localStoreAnswer asks /storage/v1 for the bucket list without a token, on a
// gateway configured with the local store.
func localStoreAnswer(t *testing.T, cfg config.Config) *httptest.ResponseRecorder {
	t.Helper()
	cfg.Mode, cfg.JWTSecret = "standalone", "made-up-secret"
	cfg.StorageProvider, cfg.StoragePath = "local", t.TempDir()
	d := depsFor(t, &cfg, &proxy.RouteManifest{Schema: "public"})

	rec := httptest.NewRecorder()
	buildStorage(d).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/bucket", nil))
	return rec
}

func TestTheLocalStoreIsNotMountedWithoutTheOptIn(t *testing.T) {
	assertStorageUnavailable(t, "no opt-in", localStoreAnswer(t, config.Config{}))
}

// The local store answering at all is the point: unauthenticated, it refuses
// the bucket list itself.
func TestTheLocalStoreIsMountedWithTheOptIn(t *testing.T) {
	rec := localStoreAnswer(t, config.Config{StorageAllowLocal: true})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("opted in: status %d, want 401 from the local store: %s", rec.Code, rec.Body.String())
	}
}
