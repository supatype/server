package config

import (
	"strings"
	"testing"
)

func TestStudioRoleSettingsAreBothOrNeither(t *testing.T) {
	cases := []struct {
		name, url, token, wantErr string
	}{
		{"neither", "", "", ""},
		{"both", "http://cp.local:8080/internal/projects/p/studio-role", "tok", ""},
		{"https", "https://cp.example.com/x", "tok", ""},
		// Cloud's template always names the URL and fills the token from a secret that an
		// unreconciled project does not have yet. That must start, with the fallback off.
		{"url only", "http://cp.local/x", "", ""},
		{"token only", "", "tok", "needs SUPATYPE_STUDIO_ROLE_URL"},
		{"relative", "/internal/studio-role", "tok", "absolute"},
		{"no host", "http:///x", "tok", "absolute"},
		{"wrong scheme", "ftp://cp.local/x", "tok", "absolute"},
		{"schemeless", "cp.local/x", "tok", "absolute"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SUPATYPE_STUDIO_ROLE_URL", tc.url)
			t.Setenv("SUPATYPE_STUDIO_ROLE_TOKEN", tc.token)
			cfg, err := Load()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if cfg.StudioRoleURL != tc.url || cfg.StudioRoleToken.Reveal() != tc.token {
					t.Fatalf("not read: %q %q", cfg.StudioRoleURL, cfg.StudioRoleToken.Reveal())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %v, want one containing %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), tc.token) && tc.token != "" {
				t.Fatalf("the error leaks the token: %v", err)
			}
		})
	}
}
