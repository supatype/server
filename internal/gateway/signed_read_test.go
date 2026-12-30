package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/config"
)

// The storage service routes on the path as written, so what matters is what it receives: a keyless
// request reaches it only as a read of one object through a token, with no credential added.
func TestAKeylessRequestReachesStorageOnlyAsASignedRead(t *testing.T) {
	r := newRig(t, "managed")
	rec := r.do(http.MethodGet, "/storage/v1/object/sign/docs/dir/a%20b.png?token=t", withTenant)
	got, ok := r.lastHit()
	if rec.Code != http.StatusOK || !ok || got.upstream != "storage" || got.requestURI != "/object/sign/docs/dir/a%20b.png?token=t" {
		t.Fatalf("signed read = %d, upstream %q saw %q", rec.Code, got.upstream, got.requestURI)
	}
	if got.header.Get("Authorization") != "" || got.header.Get("apikey") != "" {
		t.Errorf("the gateway gave the request a credential: %v", got.header)
	}

	prefixes := []string{"/storage/v1/", "//storage/v1/", "/storage//v1/", "/storage/v1//", "/storage/v1/./", "/x/../storage/v1/", "/storage%2Fv1/"}
	tails := []string{
		"object/sign/../list/docs", "object/sign/docs/../../docs/a", "object/sign/docs/..%2F..%2Fa", "object/sign/%2e%2e/a",
		"object/sign//docs/a", "object/sign/docs/a/", "object/sign%2Fdocs/a", "object%2Fsign/docs/a", "object/SIGN/docs/a",
		"object/list/docs", "object/authenticated/docs/a", "object/docs/a", "bucket", "object/sign/docs",
	}
	for _, prefix := range prefixes {
		for _, tail := range tails {
			before := len(r.hits)
			r.do(http.MethodGet, prefix+tail+"?token=t", withTenant)
			if len(r.hits) != before {
				last, _ := r.lastHit()
				t.Errorf("%s%s reached %s as %q without a key", prefix, tail, last.upstream, last.requestURI)
			}
		}
	}
}

// signedToken is what a store whose secret is secret puts in a signed URL.
func signedToken(secret, object string, expires time.Time) string {
	payload := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"b":"docs","p":%q,"exp":%d}`, object, expires.Unix()))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// With no key the token is all there is to judge a signed read by, through the whole gateway.
func TestASignedReadWithoutAKeyIsJudgedByItsTokenAlone(t *testing.T) {
	dir := t.TempDir()
	r := newRig(t, "managed", func(cfg *config.Config) {
		cfg.StorageProvider, cfg.StoragePath, cfg.StorageAllowLocal = "local", dir, true
	})
	send := func(method, path, contentType, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		withTenant(req)
		req.Header.Set("apikey", signedAPIKey(t, "service_role"))
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		r.handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := send(http.MethodPost, "/storage/v1/bucket", "application/json", `{"id":"docs","name":"docs"}`); rec.Code >= 300 {
		t.Fatalf("create bucket = %d %s", rec.Code, rec.Body)
	}
	if rec := send(http.MethodPost, "/storage/v1/object/docs/a.txt", "text/plain", "hello"); rec.Code >= 300 {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body)
	}

	later := time.Now().Add(time.Hour)
	good := signedToken(testJWTSecret, "a.txt", later)
	cases := []struct {
		name, token string
		want        int
	}{
		{"valid", good, http.StatusOK},
		{"expired", signedToken(testJWTSecret, "a.txt", time.Now().Add(-time.Minute)), http.StatusForbidden},
		{"tampered", strings.Replace(good, ".", "x.", 1), http.StatusForbidden},
		{"another project's", signedToken("another-projects-secret-of-32-characters", "a.txt", later), http.StatusForbidden},
		{"an API key", signedAPIKey(t, "service_role"), http.StatusForbidden},
	}
	for _, tc := range cases {
		rec := r.do(http.MethodGet, "/storage/v1/object/sign/docs/a.txt?token="+tc.token, withTenant)
		if rec.Code != tc.want {
			t.Errorf("%s token = %d %s, want %d", tc.name, rec.Code, rec.Body, tc.want)
		}
	}
}
