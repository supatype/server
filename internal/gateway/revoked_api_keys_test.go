package gateway

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

func unsignedJWT(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload, _ := json.Marshal(claims)
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

func TestRevokedAPIKeyGuard(t *testing.T) {
	respond := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	guard := withRevokedAPIKeys(&Deps{ManifestFor: func(*http.Request) *proxy.RouteManifest {
		return &proxy.RouteManifest{RevokedAPIKeyIDs: []string{"key-1"}}
	}})(respond)

	cases := []struct {
		name       string
		header     map[string]string
		wantStatus int
	}{
		{"revoked bearer", map[string]string{"Authorization": "Bearer " + unsignedJWT(map[string]any{"api_key_id": "key-1"})}, http.StatusUnauthorized},
		{"revoked apikey header", map[string]string{"apikey": unsignedJWT(map[string]any{"api_key_id": "key-1"})}, http.StatusUnauthorized},
		{"revoked lowercase scheme", map[string]string{"Authorization": "bearer " + unsignedJWT(map[string]any{"api_key_id": "key-1"})}, http.StatusUnauthorized},
		{"other key", map[string]string{"Authorization": "Bearer " + unsignedJWT(map[string]any{"api_key_id": "key-2"})}, http.StatusOK},
		{"user token without key id", map[string]string{"Authorization": "Bearer " + unsignedJWT(map[string]any{"sub": "user-1", "role": "authenticated"})}, http.StatusOK},
		{"revoked key id only in apikey, valid bearer", map[string]string{"Authorization": "Bearer " + unsignedJWT(map[string]any{"role": "authenticated"}), "apikey": unsignedJWT(map[string]any{"api_key_id": "key-1"})}, http.StatusUnauthorized},
		{"malformed token", map[string]string{"Authorization": "Bearer not.a.jwt"}, http.StatusOK},
		{"token without three parts", map[string]string{"Authorization": "Bearer not-a-jwt"}, http.StatusOK},
		{"unreadable payload base64", map[string]string{"Authorization": "Bearer x.%%%%.y"}, http.StatusOK},
		{"non-json payload", map[string]string{"Authorization": "Bearer x.bm90IGpzb24.y"}, http.StatusOK},
		{"no token", map[string]string{}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/rest/v1/posts", nil)
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			guard.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestRevokedAPIKeyGuardSkipsWhenListIsEmpty(t *testing.T) {
	respond := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	guard := withRevokedAPIKeys(&Deps{ManifestFor: func(*http.Request) *proxy.RouteManifest {
		return &proxy.RouteManifest{}
	}})(respond)
	req := httptest.NewRequest(http.MethodGet, "/rest/v1/posts", nil)
	req.Header.Set("Authorization", "Bearer "+unsignedJWT(map[string]any{"api_key_id": "key-1"}))
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}
