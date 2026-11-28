package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/config"
)

func TestCloudRoleLookupOnlyInManagedModeWithBothSettings(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
		want bool
	}{
		{"managed both", config.Config{Mode: "managed", StudioRoleURL: "http://cp/x", StudioRoleToken: "tok"}, true},
		{"managed url only", config.Config{Mode: "managed", StudioRoleURL: "http://cp/x"}, false},
		{"managed token only", config.Config{Mode: "managed", StudioRoleToken: "tok"}, false},
		{"standalone both", config.Config{Mode: "standalone", StudioRoleURL: "http://cp/x", StudioRoleToken: "tok"}, false},
		{"managed neither", config.Config{Mode: "managed"}, false},
	}
	for _, tc := range cases {
		if got := cloudRoleLookup(&tc.cfg) != nil; got != tc.want {
			t.Errorf("%s: lookup configured = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A member the control plane knows, with no row in this project, is admitted to
// /studio/auth/verify through the wired Studio config.
func TestManagedStudioConfigFallsBackToTheControlPlane(t *testing.T) {
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Query().Get("user_id") != "user-9" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"role":"viewer"}`))
	}))
	defer cp.Close()

	cfg := &config.Config{
		Mode: "managed", JWTSecret: "test-studio-auth-secret-32-chars!!",
		StudioRoleURL: cp.URL, StudioRoleToken: "tok",
	}
	studio := newStudioConfig(cfg, nil)
	if studio.StudioRole == nil {
		t.Fatal("no role lookup wired")
	}
	if role, ok := studio.StudioRole("user-9"); !ok || role != "viewer" {
		t.Fatalf("got %q %v", role, ok)
	}
	if _, ok := studio.StudioRole("someone-else"); ok {
		t.Fatal("an unknown user got a role")
	}
}
