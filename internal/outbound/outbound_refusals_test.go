package outbound

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
)

func send(d *Direct, body string) Result {
	return d.Send(context.Background(), Delivery{ID: "i", Attempt: 1, Body: []byte(body)})
}

func TestADirectSenderReadsItsSecretsFromTheEnvironmentWhenGivenNoReader(t *testing.T) {
	var got captured
	srv := httptest.NewServer(got.handler(http.StatusNoContent))
	defer srv.Close()
	t.Setenv(config.IntegrationSecretPrefix+"SITE_GITHUB_TOKEN", "from-env")
	d := &Direct{Target: githubTarget, GitHubBase: srv.URL, AllowPrivate: true}
	if res := send(d, `{}`); res.Outcome != Delivered {
		t.Fatalf("result = %+v", res)
	}
	if auth := got.reqs[0].Header.Get("Authorization"); auth != "Bearer from-env" {
		t.Errorf("Authorization = %q", auth)
	}
}

func TestATargetThatNamesNoSecretOrAKindWeDoNotSendToIsFinal(t *testing.T) {
	noToken := &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildGitHub, Repo: "acme/site"}
	d := &Direct{Target: func() *proxy.SiteRebuildTarget { return noToken }}
	if res := send(d, `{}`); res.Outcome != Final || !strings.Contains(res.Reason, "names no secret") {
		t.Errorf("no token: %+v", res)
	}
	noKey := &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildWebhook, URL: "https://example.com/hook"}
	d = &Direct{Target: func() *proxy.SiteRebuildTarget { return noKey }}
	if res := send(d, `{}`); res.Outcome != Final || !strings.Contains(res.Reason, "names no secret") {
		t.Errorf("no webhook secret: %+v", res)
	}
	other := &proxy.SiteRebuildTarget{Kind: "carrier-pigeon"}
	d = &Direct{Target: func() *proxy.SiteRebuildTarget { return other }}
	if res := send(d, `{}`); res.Outcome != Final || !strings.Contains(res.Reason, `"carrier-pigeon"`) {
		t.Errorf("unknown kind: %+v", res)
	}
}

func TestDirectRefusesASupatypeTargetWithoutMakingAnHTTPRequest(t *testing.T) {
	called := false
	d := &Direct{
		Target: func() *proxy.SiteRebuildTarget { return &proxy.SiteRebuildTarget{Kind: proxy.SiteRebuildSupatype} },
		Client: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			called = true
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		})},
	}
	res := send(d, `{}`)
	if res.Outcome != Final || called || !strings.Contains(res.Reason, "Supatype Cloud") {
		t.Errorf("result = %+v, called = %v", res, called)
	}
}

func TestABodyThatIsNotWhatTheTargetNeedsIsFinalAndSendsNothing(t *testing.T) {
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	secret := secrets(map[string]string{"SITE_GITHUB_TOKEN": "t", "HOOK": loadFixture(t).Secret})
	github := &Direct{Target: githubTarget, GitHubBase: srv.URL, AllowPrivate: true, Secret: secret}
	if res := send(github, `{`); res.Outcome != Final {
		t.Errorf("a body that is not JSON cannot ride in client_payload: %+v", res)
	}
	hook := &Direct{Target: webhookTarget(srv.URL), AllowPrivate: true, Secret: secret}
	if res := send(hook, `[1]`); res.Outcome != Final || !strings.Contains(res.Reason, "not a JSON object") {
		t.Errorf("a webhook body must be an object: %+v", res)
	}
	if hit {
		t.Error("nothing may be sent for a body that could not be built")
	}
}

func TestAWebhookURLThatIsNotAURLIsFinalWithoutQuotingIt(t *testing.T) {
	d := &Direct{Target: webhookTarget("%zz-secret"), Secret: secrets(map[string]string{"HOOK": loadFixture(t).Secret})}
	res := send(d, `{}`)
	if res.Outcome != Final || !strings.Contains(res.Reason, "not a URL") || strings.Contains(res.Reason, "secret") {
		t.Errorf("result = %+v", res)
	}
}

func TestAGitHubDispatchGoesToGitHubWhenNoBaseIsGiven(t *testing.T) {
	var host string
	d := &Direct{Target: githubTarget, Secret: secrets(map[string]string{"SITE_GITHUB_TOKEN": "t"}), Client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		host = r.URL.Host
		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}}
	if res := send(d, `{}`); res.Outcome != Delivered || host != "api.github.com" {
		t.Errorf("result %+v, host %q", res, host)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestARequestThatCannotBeBuiltIsFinal(t *testing.T) {
	var noContext context.Context
	secret := secrets(map[string]string{"SITE_GITHUB_TOKEN": "t", "HOOK": loadFixture(t).Secret})
	targets := map[string]*Direct{
		"github":  {Target: githubTarget, Secret: secret},
		"webhook": {Target: webhookTarget("https://example.com/hook"), Secret: secret},
	}
	for name, d := range targets {
		if res := d.Send(noContext, Delivery{ID: "i", Body: []byte(`{}`)}); res.Outcome != Final {
			t.Errorf("%s: %+v", name, res)
		}
	}
}

func TestARetryAfterGivenAsADateIsFollowedWhenItIsSoonAndDroppedWhenPast(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	soon := http.Header{"Retry-After": {now.Add(90 * time.Second).Format(http.TimeFormat)}}
	if got := Classify(429, soon, now); got.RetryAfter != 90*time.Second {
		t.Errorf("a date 90 seconds ahead: %+v", got)
	}
	past := http.Header{"Retry-After": {now.Add(-time.Minute).Format(http.TimeFormat)}}
	if got := Classify(429, past, now); got.RetryAfter != 0 {
		t.Errorf("a date in the past: %+v", got)
	}
}

func TestControlPlaneRefusesABodyAndAnAddressItCannotUse(t *testing.T) {
	c := &ControlPlane{BaseURL: "https://cp.example", TenantID: "t", Secret: "s"}
	if res := send2(c, `{`); res.Outcome != Final {
		t.Errorf("a body that is not JSON: %+v", res)
	}
	bad := &ControlPlane{BaseURL: "http://[::1", TenantID: "t", Secret: "s"}
	if res := send2(bad, `{}`); res.Outcome != Final {
		t.Errorf("an address that is not a URL: %+v", res)
	}
}

func send2(c *ControlPlane, body string) Result {
	return c.Send(context.Background(), Delivery{ID: "i", Attempt: 1, Body: []byte(body)})
}

func TestControlPlaneThatCannotBeReachedIsRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	gone := srv.URL
	srv.Close()
	c := &ControlPlane{BaseURL: gone, TenantID: "t", Secret: "s"}
	if res := send2(c, `{}`); res.Outcome != Retry || strings.Contains(res.Reason, gone) {
		t.Errorf("result = %+v", res)
	}
}

func TestControlPlaneAnswersItCannotUseAreRetriedAndAWaitOutOfRangeIsDropped(t *testing.T) {
	answers := map[string]time.Duration{
		`not json`: 0,
		`{"data":{"outcome":"retry","retryAfterSeconds":-5}}`:      0,
		`{"data":{"outcome":"retry","retryAfterSeconds":9999999}}`: 0,
		`{"data":{"outcome":"retry","retryAfterSeconds":20}}`:      20 * time.Second,
	}
	for answer, wait := range answers {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
		res := send2(&ControlPlane{BaseURL: srv.URL, TenantID: "t", Secret: "s"}, `{}`)
		srv.Close()
		if res.Outcome != Retry || res.RetryAfter != wait {
			t.Errorf("%s: %+v", answer, res)
		}
	}
}
