package mailsend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/supatype/server/internal/auth/mailer/resendclient"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/outbound"
)

// maxAnswer is the most of a Resend answer that is read.
const maxAnswer = 64 << 10

type resendSender struct {
	endpoint string
	apiKey   string
	from     string
	client   *http.Client
}

type resendAnswer struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Message string `json:"message"`
}

func resendFromConfig(cfg *conf.GlobalConfiguration) Sender {
	if cfg.Mailer.ResendAPIKey == "" || cfg.Mailer.ResendFrom == "" {
		return checked{unavailable{}}
	}
	return checked{&resendSender{
		endpoint: resendclient.Endpoint,
		apiKey:   cfg.Mailer.ResendAPIKey,
		from:     cfg.Mailer.ResendFrom,
		// A redirect is an answer, not somewhere to send the key.
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}}
}

func (s *resendSender) Send(ctx context.Context, m Message) Result {
	req, err := resendclient.NewRequest(ctx, s.endpoint, s.apiKey, resendclient.Email{
		From: s.from, To: m.To, Subject: m.Subject, HTML: m.HTML, Text: m.Text,
	})
	if err != nil {
		return final("the email request could not be built")
	}
	req.Header.Set("Idempotency-Key", m.IdempotencyKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return retry(unanswered(ctx, err, "the mail provider"))
	}
	defer func() { _ = resp.Body.Close() }()
	var answer resendAnswer
	// An unreadable body leaves the fields empty, and the status still decides.
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&answer)
	return s.classify(resp, answer)
}

// classify follows outbound.Classify, and reads the error names Resend documents at
// https://resend.com/docs/api-reference/errors.
func (s *resendSender) classify(resp *http.Response, answer resendAnswer) Result {
	base := outbound.Classify(resp.StatusCode, resp.Header, time.Now())
	if base.Outcome == outbound.Delivered {
		return Result{Outcome: outbound.Delivered, ProviderID: answer.ID}
	}
	res := Result{Outcome: base.Outcome}
	what := "the mail provider answered " + strconv.Itoa(resp.StatusCode)
	switch answer.Name {
	case "daily_quota_exceeded":
		what = "the Resend daily sending quota is used up"
	case "monthly_quota_exceeded":
		what = "the Resend monthly sending quota is used up"
	case "concurrent_idempotent_requests", "resource_locked":
		res.Outcome = outbound.Retry
	}
	if res.Outcome == outbound.Retry {
		res.RetryAfter = outbound.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	res.Reason = answered(what, answer.Message, []string{s.apiKey})
	return res
}
