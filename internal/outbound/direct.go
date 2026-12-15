package outbound

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/supatype/server/internal/cimd"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/integrations/netguard"
	"github.com/supatype/server/internal/proxy"
)

// DefaultGitHubEvent is the repository_dispatch event type a GitHub target gets when it names none.
const DefaultGitHubEvent = "supatype-content"

// GitHubAPI is the address GitHub dispatches are sent to.
const GitHubAPI = "https://api.github.com"

// userAgent names this sender to the target.
const userAgent = "supatype-site-rebuild"

// webhookType is the type key a plain webhook's body carries beside the common body.
const webhookType = "site.rebuild"

// Direct sends from this process. It reads the target from the manifest on every attempt, and its
// secrets from the environment at the moment of use (SUPATYPE_INTEGRATION_<NAME>), so a rotated
// secret needs no restart.
type Direct struct {
	// Target returns the target being served right now, or nil for none.
	Target func() *proxy.SiteRebuildTarget
	// Secret reads a named secret. Nil means config.IntegrationSecret.
	Secret func(name string) (string, bool)
	// AllowPrivate turns off the address guard and the https requirement, for a target on the
	// project's own network. Self-host only.
	AllowPrivate bool
	// GitHubBase replaces GitHubAPI, for tests.
	GitHubBase string
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
	// Client replaces the guarded client, for tests.
	Client *http.Client
}

// Send makes one attempt: sign, post, classify.
func (d *Direct) Send(ctx context.Context, del Delivery) Result {
	req, err := d.request(ctx, del)
	if err != nil {
		return Result{Outcome: Final, Reason: err.Error()}
	}
	resp, err := d.client().Do(req)
	if err != nil {
		return failedAttempt(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return Classify(resp.StatusCode, resp.Header, d.now())
}

func (d *Direct) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Direct) client() *http.Client {
	if d.Client != nil {
		return d.Client
	}
	return netguard.Client(AttemptTimeout, d.AllowPrivate)
}

func (d *Direct) reader() func(string) (string, bool) {
	if d.Secret != nil {
		return d.Secret
	}
	return config.IntegrationSecret
}

func (d *Direct) secret(ref *proxy.EnvRef) (string, error) {
	if ref == nil || ref.Env == "" {
		return "", errors.New("the target names no secret")
	}
	value, ok := d.reader()(ref.Env)
	if !ok {
		return "", fmt.Errorf("the secret %s is not set", ref.Env)
	}
	return value, nil
}

// request builds the signed request for the target being served now.
func (d *Direct) request(ctx context.Context, del Delivery) (*http.Request, error) {
	var target *proxy.SiteRebuildTarget
	if d.Target != nil {
		target = d.Target()
	}
	switch {
	case target == nil:
		return nil, errors.New("there is no rebuild target")
	case target.Kind == proxy.SiteRebuildGitHub:
		return d.githubRequest(ctx, target, del)
	case target.Kind == proxy.SiteRebuildWebhook:
		return d.webhookRequest(ctx, target, del)
	case target.Kind == proxy.SiteRebuildSupatype:
		return nil, errors.New("the supatype target builds on Supatype Cloud; this server sends directly only to github and webhook targets")
	}
	return nil, fmt.Errorf("the target kind %q is not one this server sends to", target.Kind)
}

// githubDispatch is the body of a repository_dispatch call.
type githubDispatch struct {
	ClientPayload json.RawMessage `json:"client_payload"`
	EventType     string          `json:"event_type"`
}

func (d *Direct) githubRequest(ctx context.Context, t *proxy.SiteRebuildTarget, del Delivery) (*http.Request, error) {
	token, err := d.secret(t.Token)
	if err != nil {
		return nil, err
	}
	event := t.Event
	if event == "" {
		event = DefaultGitHubEvent
	}
	body, err := json.Marshal(githubDispatch{EventType: event, ClientPayload: del.Body})
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(d.GitHubBase, "/")
	if base == "" {
		base = GitHubAPI
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/repos/"+t.Repo+"/dispatches", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return commonHeaders(req), nil
}

func (d *Direct) webhookRequest(ctx context.Context, t *proxy.SiteRebuildTarget, del Delivery) (*http.Request, error) {
	address, key, err := d.webhookTarget(t)
	if err != nil {
		return nil, err
	}
	body, err := withType(del.Body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("the webhook request could not be built")
	}
	stamp := d.now().Unix()
	req.Header.Set("webhook-id", del.ID)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(stamp, 10))
	req.Header.Set("webhook-signature", Sign(key, del.ID, stamp, body))
	return commonHeaders(req), nil
}

// webhookTarget is the address to post to and the key to sign with. The address is read now and judged
// now, whether it was written in the config or held in the environment. It is never put in an error,
// since a build hook URL is itself the secret.
func (d *Direct) webhookTarget(t *proxy.SiteRebuildTarget) (string, []byte, error) {
	address, err := t.WebhookURL(d.reader())
	if err != nil {
		return "", nil, err
	}
	if err := d.checkWebhookURL(address); err != nil {
		return "", nil, err
	}
	secret, err := d.secret(t.Secret)
	if err != nil {
		return "", nil, err
	}
	key, err := ParseSecret(secret)
	return address, key, err
}

func commonHeaders(req *http.Request) *http.Request {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	return req
}

// checkWebhookURL refuses anything but https, unless private addresses are allowed.
func (d *Direct) checkWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("the webhook URL is not a URL")
	}
	if u.Scheme != "https" && !(d.AllowPrivate && u.Scheme == "http") {
		return errors.New("the webhook URL must be https")
	}
	return nil
}

// withType adds the type key a plain webhook's body carries.
func withType(body []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("the rebuild body is not a JSON object: %w", err)
	}
	fields["type"] = json.RawMessage(strconv.Quote(webhookType))
	return json.Marshal(fields)
}

// failedAttempt classifies an attempt that got no answer. An address the guard refuses is final,
// since it will not change; anything else may pass. The reason never carries the URL, which may hold
// a secret.
func failedAttempt(err error) Result {
	if errors.Is(err, cimd.ErrBlockedAddress) {
		return Result{Outcome: Final, Reason: "the target's address is not a public one"}
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return Result{Outcome: Retry, Reason: "the target could not be reached: " + err.Error()}
}
