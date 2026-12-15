package outbound

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/supatype/server/internal/proxy"
)

type fixture struct {
	Secret    string `json:"secret"`
	ID        string `json:"id"`
	Timestamp int64  `json:"timestamp"`
	Body      string `json:"body"`
	Signature string `json:"signature"`
}

func loadFixture(t *testing.T) fixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/signature_fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSignMatchesTheSharedFixture(t *testing.T) {
	f := loadFixture(t)
	key, err := ParseSecret(f.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if got := Sign(key, f.ID, f.Timestamp, []byte(f.Body)); got != f.Signature {
		t.Errorf("signature = %s, want %s", got, f.Signature)
	}
}

func TestParseSecretRefusesWhatIsNotWhsecBase64(t *testing.T) {
	for _, bad := range []string{"", "plain", "whsec_", "whsec_!!!notbase64"} {
		if _, err := ParseSecret(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestClassifyFollowsTheContract(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	cases := map[int]Outcome{204: Delivered, 200: Delivered, 408: Retry, 429: Retry, 500: Retry, 503: Retry, 400: Final, 401: Final, 404: Final, 302: Final}
	for status, want := range cases {
		if got := Classify(status, http.Header{}, now).Outcome; got != want {
			t.Errorf("status %d = %s, want %s", status, got, want)
		}
	}
	h := http.Header{"Retry-After": {"120"}}
	if got := Classify(429, h, now).RetryAfter; got != 2*time.Minute {
		t.Errorf("Retry-After 120 = %v", got)
	}
	h.Set("Retry-After", "601")
	if got := Classify(429, h, now).RetryAfter; got != 0 {
		t.Errorf("a Retry-After over ten minutes must be ignored, got %v", got)
	}
	if got := Classify(503, http.Header{"Retry-After": {"30"}}, now).RetryAfter; got != 0 {
		t.Errorf("only a 429's Retry-After is honoured, got %v", got)
	}
}

type captured struct {
	mu   sync.Mutex
	reqs []*http.Request
	body [][]byte
}

func (c *captured) handler(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.reqs = append(c.reqs, r)
		c.body = append(c.body, raw)
		c.mu.Unlock()
		w.WriteHeader(status)
	}
}

func githubTarget() *proxy.SiteRebuildTarget {
	return &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildGitHub, Repo: "acme/site", Token: &proxy.EnvRef{Env: "SITE_GITHUB_TOKEN"}}
}

func secrets(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) { v, ok := values[name]; return v, ok }
}

func TestGitHubDispatchCarriesTheBodyAndTheHeaders(t *testing.T) {
	var got captured
	srv := httptest.NewServer(got.handler(http.StatusNoContent))
	defer srv.Close()
	d := &Direct{Target: githubTarget, GitHubBase: srv.URL, AllowPrivate: true, Secret: secrets(map[string]string{"SITE_GITHUB_TOKEN": "tok"})}
	res := d.Send(context.Background(), Delivery{ID: "id-1", Attempt: 1, Body: []byte(`{"rebuildId":"id-1"}`)})
	if res.Outcome != Delivered || res.Status != 204 {
		t.Fatalf("result = %+v", res)
	}
	r := got.reqs[0]
	if r.URL.Path != "/repos/acme/site/dispatches" || r.Header.Get("Authorization") != "Bearer tok" ||
		r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" ||
		r.Header.Get("User-Agent") != "supatype-site-rebuild" || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("request = %s %v", r.URL.Path, r.Header)
	}
	if string(got.body[0]) != `{"client_payload":{"rebuildId":"id-1"},"event_type":"supatype-content"}` {
		t.Errorf("body = %s", got.body[0])
	}
	if r.Header.Get("webhook-signature") != "" {
		t.Error("GitHub's token is the authentication, so no signature is added")
	}
}

func webhookTarget(url string) func() *proxy.SiteRebuildTarget {
	return func() *proxy.SiteRebuildTarget {
		return &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URL: url, Secret: &proxy.EnvRef{Env: "HOOK"}}
	}
}

func TestWebhookIsSignedWithStandardWebhooksAndKeepsItsIDAcrossAttempts(t *testing.T) {
	f := loadFixture(t)
	var got captured
	srv := httptest.NewServer(got.handler(http.StatusOK))
	defer srv.Close()
	clock := time.Unix(f.Timestamp, 0)
	d := &Direct{Target: webhookTarget(srv.URL), AllowPrivate: true, Secret: secrets(map[string]string{"HOOK": f.Secret}), Now: func() time.Time { return clock }}
	for attempt := 1; attempt <= 2; attempt++ {
		d.Send(context.Background(), Delivery{ID: f.ID, Attempt: attempt, Body: []byte(`{"rebuildId":"x"}`)})
		clock = clock.Add(30 * time.Second)
	}
	first, second := got.reqs[0], got.reqs[1]
	if first.Header.Get("webhook-id") != f.ID || second.Header.Get("webhook-id") != f.ID {
		t.Error("webhook-id must be the same on every attempt")
	}
	if first.Header.Get("webhook-timestamp") == second.Header.Get("webhook-timestamp") || first.Header.Get("webhook-signature") == second.Header.Get("webhook-signature") {
		t.Error("the timestamp and signature must be new on each attempt")
	}
	key, _ := ParseSecret(f.Secret)
	stamp, _ := strconv.ParseInt(first.Header.Get("webhook-timestamp"), 10, 64)
	if want := Sign(key, f.ID, stamp, got.body[0]); first.Header.Get("webhook-signature") != want {
		t.Errorf("signature = %s, want %s over the body that was sent", first.Header.Get("webhook-signature"), want)
	}
	if !strings.Contains(string(got.body[0]), `"type":"site.rebuild"`) {
		t.Errorf("body = %s", got.body[0])
	}
}

func TestStatusesAreRetriedOrFinalAsTheContractSays(t *testing.T) {
	cases := map[int]Outcome{500: Retry, 502: Retry, 429: Retry, 408: Retry, 400: Final, 404: Final, 302: Final, 204: Delivered}
	for status, want := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if status == 302 {
				w.Header().Set("Location", "http://127.0.0.1:1/elsewhere")
			}
			w.WriteHeader(status)
		}))
		d := &Direct{Target: githubTarget, GitHubBase: srv.URL, AllowPrivate: true, Secret: secrets(map[string]string{"SITE_GITHUB_TOKEN": "t"})}
		if got := d.Send(context.Background(), Delivery{ID: "i", Attempt: 1, Body: []byte(`{}`)}); got.Outcome != want {
			t.Errorf("status %d = %s, want %s (%+v)", status, got.Outcome, want, got)
		}
		srv.Close()
	}
}

func TestATimeoutIsRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()
	d := &Direct{Target: githubTarget, GitHubBase: srv.URL, Client: &http.Client{Timeout: 50 * time.Millisecond}, Secret: secrets(map[string]string{"SITE_GITHUB_TOKEN": "t"})}
	got := d.Send(context.Background(), Delivery{ID: "i", Attempt: 1, Body: []byte(`{}`)})
	if got.Outcome != Retry || got.Status != 0 {
		t.Errorf("result = %+v", got)
	}
}

func TestAPrivateAddressIsRefusedAndNotRetried(t *testing.T) {
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hit = true }))
	defer srv.Close()
	d := &Direct{Target: githubTarget, GitHubBase: srv.URL, Secret: secrets(map[string]string{"SITE_GITHUB_TOKEN": "t"})}
	got := d.Send(context.Background(), Delivery{ID: "i", Attempt: 1, Body: []byte(`{}`)})
	if got.Outcome != Final || hit {
		t.Errorf("result = %+v, reached the server = %v", got, hit)
	}
	if strings.Contains(got.Reason, srv.URL) {
		t.Errorf("the reason must not carry the URL: %q", got.Reason)
	}
}

func TestAWebhookMustBeHTTPSUnlessPrivateAddressesAreAllowed(t *testing.T) {
	secret := secrets(map[string]string{"HOOK": loadFixture(t).Secret})
	d := &Direct{Target: webhookTarget("http://example.com/hook"), Secret: secret}
	if got := d.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)}); got.Outcome != Final || !strings.Contains(got.Reason, "https") {
		t.Errorf("result = %+v", got)
	}
}

func TestAMissingSecretOrTargetIsFinalAndNamesTheSecretNotItsValue(t *testing.T) {
	d := &Direct{Target: githubTarget, Secret: secrets(nil)}
	if got := d.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)}); got.Outcome != Final || !strings.Contains(got.Reason, "SITE_GITHUB_TOKEN") {
		t.Errorf("result = %+v", got)
	}
	none := &Direct{Target: func() *proxy.SiteRebuildTarget { return nil }}
	if got := none.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)}); got.Outcome != Final {
		t.Errorf("result = %+v", got)
	}
}

func TestControlPlaneSendsTheSignedRequestAndReadsTheVerdict(t *testing.T) {
	var got captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got.mu.Lock()
		got.reqs, got.body = append(got.reqs, r), append(got.body, raw)
		got.mu.Unlock()
		_, _ = w.Write([]byte(`{"data":{"outcome":"retry","status":503,"retryAfterSeconds":45,"reason":"busy"}}`))
	}))
	defer srv.Close()
	now := time.Unix(1700000000, 0)
	c := &ControlPlane{BaseURL: srv.URL, TenantID: "abcd1234", Secret: "internal", Now: func() time.Time { return now }}
	res := c.Send(context.Background(), Delivery{ID: "id-9", Attempt: 2, Body: []byte(`{"project":"abcd1234"}`)})
	if res.Outcome != Retry || res.Status != 503 || res.RetryAfter != 45*time.Second || res.Reason != "busy" {
		t.Errorf("result = %+v", res)
	}
	r := got.reqs[0]
	wantBody := `{"rebuildId":"id-9","attempt":2,"payload":{"project":"abcd1234"}}`
	ts, sig := signedWithBody("internal", "/internal/site-rebuilds/abcd1234/send", wantBody, now)
	if r.URL.Path != "/internal/site-rebuilds/abcd1234/send" || r.Header.Get("X-Supatype-Internal-Ts") != ts || r.Header.Get("X-Supatype-Internal-Sig") != sig {
		t.Errorf("request = %s %v", r.URL.Path, r.Header)
	}
	if got, want := r.Header.Get("X-Supatype-Body-Sha256"), hexSHA256(wantBody); got != want {
		t.Errorf("X-Supatype-Body-Sha256 = %q, want %q", got, want)
	}
	if string(got.body[0]) != wantBody {
		t.Errorf("body = %s", got.body[0])
	}
}

// signedWithBody is the rule the control plane checks, written out apart from the code under test:
// HMAC-SHA256 over "<unix>\nPOST\n<path>\n<hex sha256 of the body>", as v1=<hex>.
func signedWithBody(secret, path, body string, now time.Time) (ts, sig string) {
	ts = strconv.FormatInt(now.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "\nPOST\n" + path + "\n" + hexSHA256(body)))
	return ts, "v1=" + hex.EncodeToString(mac.Sum(nil))
}

func hexSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// A captured request replayed with a different body must not verify under the captured signature.
func TestControlPlaneAsksToEnqueueABuildForASupatypeTarget(t *testing.T) {
	var got captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got.mu.Lock()
		got.reqs, got.body = append(got.reqs, r), append(got.body, raw)
		got.mu.Unlock()
		_, _ = w.Write([]byte(`{"data":{"buildId":"build-7","status":"queued","sourceSha256":"abc"}}`))
	}))
	defer srv.Close()
	now := time.Unix(1700000000, 0)
	target := &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildSupatype}
	c := &ControlPlane{
		BaseURL: srv.URL, TenantID: "abcd1234", Secret: "internal", Now: func() time.Time { return now },
		Target: func() *proxy.SiteRebuildTarget { return target },
	}
	res := c.Send(context.Background(), Delivery{ID: "id-9", Attempt: 2, Body: []byte(`{"project":"abcd1234"}`)})
	if res.Outcome != Delivered || res.Status != http.StatusOK || res.BuildID != "build-7" {
		t.Errorf("result = %+v, want delivered with build-7", res)
	}
	r := got.reqs[0]
	wantBody := `{"rebuildId":"id-9","attempt":2,"payload":{"project":"abcd1234"}}`
	wantPath := "/internal/site-rebuilds/abcd1234/builds"
	ts, sig := signedWithBody("internal", wantPath, wantBody, now)
	if r.URL.Path != wantPath || r.Header.Get("X-Supatype-Internal-Ts") != ts || r.Header.Get("X-Supatype-Internal-Sig") != sig {
		t.Errorf("request = %s %v", r.URL.Path, r.Header)
	}
	if got := r.Header.Get("X-Supatype-Body-Sha256"); got != hexSHA256(wantBody) {
		t.Errorf("X-Supatype-Body-Sha256 = %q", got)
	}
	if string(got.body[0]) != wantBody {
		t.Errorf("body = %s", got.body[0])
	}
}

func TestControlPlaneKeepsSendingForGithubAndWebhookTargets(t *testing.T) {
	for _, target := range []*proxy.SiteRebuildTarget{
		{Kind: proxy.SiteRebuildGitHub, Repo: "acme/site"},
		{Kind: proxy.SiteRebuildWebhook, URL: "https://hooks.example.com/x"},
	} {
		var got captured
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got.mu.Lock()
			got.reqs = append(got.reqs, r)
			got.mu.Unlock()
			_, _ = w.Write([]byte(`{"data":{"outcome":"delivered","status":204}}`))
		}))
		c := &ControlPlane{BaseURL: srv.URL, TenantID: "t", Secret: "s", Target: func() *proxy.SiteRebuildTarget { return target }}
		res := c.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)})
		srv.Close()
		if res.Outcome != Delivered || res.Status != 204 || res.BuildID != "" || got.reqs[0].URL.Path != "/internal/site-rebuilds/t/send" {
			t.Errorf("%s: result %+v, path %s", target.Kind, res, got.reqs[0].URL.Path)
		}
	}
}

func TestControlPlaneAnExtendedSendAnswerWithABuildIDIsDelivered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"buildId":"build-9","reason":"queued"}}`))
	}))
	defer srv.Close()
	c := &ControlPlane{BaseURL: srv.URL, TenantID: "t", Secret: "s"}
	res := c.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)})
	if res.Outcome != Delivered || res.BuildID != "build-9" || res.Status != http.StatusOK {
		t.Errorf("result = %+v, want delivered with build-9", res)
	}
}

func TestControlPlaneBuildAnswerWithoutABuildIDIsRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"outcome":"delivered"}}`))
	}))
	defer srv.Close()
	c := &ControlPlane{BaseURL: srv.URL, TenantID: "t", Secret: "s", Target: func() *proxy.SiteRebuildTarget {
		return &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildSupatype}
	}}
	if got := c.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)}); got.Outcome != Retry || got.BuildID != "" {
		t.Errorf("result = %+v, want a retry", got)
	}
}

func TestControlPlaneSignatureCoversTheBody(t *testing.T) {
	var sigs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sigs = append(sigs, r.Header.Get("X-Supatype-Internal-Sig"))
		_, _ = w.Write([]byte(`{"data":{"outcome":"delivered"}}`))
	}))
	defer srv.Close()
	c := &ControlPlane{BaseURL: srv.URL, TenantID: "t", Secret: "s", Now: func() time.Time { return time.Unix(1700000000, 0) }}
	c.Send(context.Background(), Delivery{ID: "a", Body: []byte(`{"x":1}`)})
	c.Send(context.Background(), Delivery{ID: "a", Body: []byte(`{"x":2}`)})
	if len(sigs) != 2 || sigs[0] == sigs[1] {
		t.Errorf("two bodies, same time and path, signed alike: %v", sigs)
	}
}

func TestControlPlaneRefusalsAreFinalAndATrouble429OrServerErrorIsRetried(t *testing.T) {
	for status, want := range map[int]Outcome{401: Final, 400: Final, 409: Final, 422: Final, 429: Retry, 500: Retry, 502: Retry} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		c := &ControlPlane{BaseURL: srv.URL, TenantID: "t", Secret: "s"}
		if got := c.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)}); got.Outcome != want {
			t.Errorf("status %d = %s, want %s", status, got.Outcome, want)
		}
		srv.Close()
	}
}

func TestControlPlaneAnAnswerItCannotReadIsRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"data":{}}`)) }))
	defer srv.Close()
	c := &ControlPlane{BaseURL: srv.URL, TenantID: "t", Secret: "s"}
	if got := c.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)}); got.Outcome != Retry {
		t.Errorf("result = %+v", got)
	}
}

func envURLTarget(name string) func() *proxy.SiteRebuildTarget {
	return func() *proxy.SiteRebuildTarget {
		return &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URLEnv: &proxy.EnvRef{Env: name}, Secret: &proxy.EnvRef{Env: "HOOK"}}
	}
}

func TestAWebhookURLNamedByEnvIsReadAtSendTime(t *testing.T) {
	f := loadFixture(t)
	var got captured
	srv := httptest.NewServer(got.handler(http.StatusOK))
	defer srv.Close()
	values := map[string]string{"HOOK": f.Secret, "BUILD_HOOK": srv.URL + "/build/abc"}
	d := &Direct{Target: envURLTarget("BUILD_HOOK"), AllowPrivate: true, Secret: func(name string) (string, bool) { v, ok := values[name]; return v, ok }}
	if res := d.Send(context.Background(), Delivery{ID: f.ID, Attempt: 1, Body: []byte(`{}`)}); res.Outcome != Delivered {
		t.Fatalf("result = %+v", res)
	}
	if got.reqs[0].URL.Path != "/build/abc" {
		t.Errorf("path = %s", got.reqs[0].URL.Path)
	}
	values["BUILD_HOOK"] = srv.URL + "/build/rotated"
	d.Send(context.Background(), Delivery{ID: f.ID, Attempt: 2, Body: []byte(`{}`)})
	if got.reqs[1].URL.Path != "/build/rotated" {
		t.Errorf("a rotated URL was not read again: %s", got.reqs[1].URL.Path)
	}
}

func TestAnUnsetURLEnvIsFinalNamesTheVariableAndSendsNothing(t *testing.T) {
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	d := &Direct{Target: envURLTarget("BUILD_HOOK"), AllowPrivate: true, Secret: secrets(map[string]string{"HOOK": loadFixture(t).Secret})}
	got := d.Send(context.Background(), Delivery{ID: "i", Attempt: 1, Body: []byte(`{}`)})
	if got.Outcome != Final || hit || got.Reason != "the secret BUILD_HOOK is not set" {
		t.Errorf("result = %+v, reached = %v", got, hit)
	}
}

func TestAResolvedURLStillMeetsTheHTTPSRuleAndTheAddressGuardAndIsNeverQuoted(t *testing.T) {
	secret := "https-only-secret-path"
	f := loadFixture(t)
	values := map[string]string{"HOOK": f.Secret, "BUILD_HOOK": "http://example.com/" + secret}
	d := &Direct{Target: envURLTarget("BUILD_HOOK"), Secret: func(n string) (string, bool) { v, ok := values[n]; return v, ok }}
	got := d.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)})
	if got.Outcome != Final || !strings.Contains(got.Reason, "https") || strings.Contains(got.Reason, secret) {
		t.Errorf("http result = %+v", got)
	}
	var hit bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	values["BUILD_HOOK"] = srv.URL + "/" + secret
	got = d.Send(context.Background(), Delivery{ID: "i", Body: []byte(`{}`)})
	if got.Outcome != Final || hit || strings.Contains(got.Reason, secret) || strings.Contains(got.Reason, srv.URL) {
		t.Errorf("private address result = %+v, reached = %v", got, hit)
	}
}
