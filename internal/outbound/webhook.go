package outbound

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/supatype/server/internal/integrations/netguard"
)

// SignedWebhook makes one signed POST to a schema-declared webhook target, using the same Standard
// Webhooks signing, response classification and guarded transport as the site rebuild sender. The
// caller owns retry state and reads URL and secret at send time.
type SignedWebhook struct {
	// AllowPrivate permits http and private addresses for a self-host receiver on the project's own
	// network. Off by default.
	AllowPrivate bool
	// Now is the clock for the signing timestamp. Nil means time.Now.
	Now func() time.Time
	// Client replaces the guarded client, for tests.
	Client *http.Client
}

// Send makes one attempt against address with key and classifies the answer.
func (s *SignedWebhook) Send(ctx context.Context, del Delivery, address string, key []byte) Result {
	if err := checkSignedURL(address, s.AllowPrivate); err != nil {
		return Result{Outcome: Final, Reason: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(del.Body))
	if err != nil {
		return Result{Outcome: Final, Reason: "the webhook request could not be built"}
	}
	stamp := s.now().Unix()
	req.Header.Set("webhook-id", del.ID)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(stamp, 10))
	req.Header.Set("webhook-signature", Sign(key, del.ID, stamp, del.Body))
	if del.Event != "" {
		req.Header.Set("X-Supatype-Event", del.Event)
	}
	commonHeaders(req)
	req.Header.Set("User-Agent", "supatype-webhook")
	resp, err := s.client().Do(req)
	if err != nil {
		return failedAttempt(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return Classify(resp.StatusCode, resp.Header, s.now())
}

func (s *SignedWebhook) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *SignedWebhook) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return netguard.Client(AttemptTimeout, s.AllowPrivate)
}

func checkSignedURL(raw string, allowPrivate bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("the webhook URL is not a URL")
	}
	if u.Scheme != "https" && !(allowPrivate && u.Scheme == "http") {
		return errors.New("the webhook URL must be https")
	}
	return nil
}
