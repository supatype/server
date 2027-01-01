package mailsend

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/outbound"
)

const sesSecret = "ses-secret-456"

func sesAgainst(t *testing.T, h http.HandlerFunc) Sender {
	t.Helper()
	// Keep the machine's own AWS files out of the test.
	none := filepath.Join(t.TempDir(), "none")
	t.Setenv("AWS_CONFIG_FILE", none)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", none)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cfg := &conf.GlobalConfiguration{}
	cfg.Mailer.MailerProvider = "ses"
	cfg.Mailer.SESFrom = "shop@mail.test"
	cfg.Mailer.SESAccessKeyID = "AKIAPROJECT"
	cfg.Mailer.SESSecretAccessKey = sesSecret
	cfg.Mailer.SESRegion = "eu-west-2"
	s, ok := FromConfig(cfg, true).(checked).next.(*sesSender)
	require.True(t, ok)
	s.options = append(s.options, func(o *sesv2.Options) { o.BaseEndpoint = aws.String(srv.URL) })
	return checked{s}
}

func TestSESSendsBothParts(t *testing.T) {
	var body string
	s := sesAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		_, _ = io.WriteString(w, `{"MessageId":"ses-1"}`)
	})
	got := s.Send(context.Background(), hello)
	assert.Equal(t, Result{Outcome: outbound.Delivered, ProviderID: "ses-1"}, got)
	assert.Contains(t, body, `"Html"`)
	assert.Contains(t, body, `"Text"`)
	assert.Contains(t, body, "ada@mail.test")
}

func TestSESAnswers(t *testing.T) {
	cases := []struct {
		status  int
		code    string
		outcome outbound.Outcome
	}{
		{429, "TooManyRequestsException", outbound.Retry},
		{400, "ThrottlingException", outbound.Retry},
		{400, "LimitExceededException", outbound.Retry},
		{500, "InternalFailure", outbound.Retry},
		{503, "ServiceUnavailable", outbound.Retry},
		{400, "MessageRejected", outbound.Final},
		{400, "SendingPausedException", outbound.Final},
		{403, "AccessDeniedException", outbound.Final},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			var calls atomic.Int32
			s := sesAgainst(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set("X-Amzn-Errortype", c.code)
				w.Header().Set("Retry-After", "9")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, `{"message":"nope `+sesSecret+`"}`)
			})
			got := s.Send(context.Background(), hello)
			assert.Equal(t, c.outcome, got.Outcome)
			assert.Contains(t, got.Reason, c.code)
			assert.NotContains(t, got.Reason, sesSecret)
			assert.Equal(t, int32(1), calls.Load(), "the caller owns retries")
			if c.outcome == outbound.Retry {
				assert.Equal(t, 9*time.Second, got.RetryAfter)
			}
		})
	}
}

func TestSESTimeoutRetries(t *testing.T) {
	release := make(chan struct{})
	s := sesAgainst(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	got := s.Send(ctx, hello)
	assert.Equal(t, Result{Outcome: outbound.Retry, Reason: "the mail provider did not answer in time"}, got)
}

func TestSESNoConnectionRetries(t *testing.T) {
	s := sesAgainst(t, func(http.ResponseWriter, *http.Request) {}).(checked).next.(*sesSender)
	s.options = append(s.options, func(o *sesv2.Options) { o.BaseEndpoint = aws.String("http://127.0.0.1:1") })
	got := s.Send(context.Background(), hello)
	assert.Equal(t, Result{Outcome: outbound.Retry, Reason: "the mail provider could not be reached"}, got)
}

func TestSESUnreadableSuccessIsDelivered(t *testing.T) {
	s := sesAgainst(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<not json") })
	assert.Equal(t, outbound.Delivered, s.Send(context.Background(), hello).Outcome)
}

func TestSESWithoutARegionIsNoAccount(t *testing.T) {
	none := filepath.Join(t.TempDir(), "none")
	for name, value := range map[string]string{
		"AWS_CONFIG_FILE": none, "AWS_SHARED_CREDENTIALS_FILE": none, "AWS_REGION": "", "AWS_DEFAULT_REGION": "",
	} {
		t.Setenv(name, value)
	}
	cfg := &conf.GlobalConfiguration{}
	cfg.Mailer.MailerProvider = "ses"
	cfg.Mailer.SESFrom = "shop@mail.test"
	got := FromConfig(cfg, true).Send(context.Background(), hello)
	assert.Equal(t, Result{Outcome: outbound.Final, Reason: "no mail account is set up"}, got)
}
