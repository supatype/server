package mailsend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/outbound"
)

const resendKey = "re_secret_123"

func resendAgainst(t *testing.T, h http.HandlerFunc) Sender {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	s, ok := FromConfig(resendConfig(resendKey, "shop@mail.test"), true).(checked).next.(*resendSender)
	require.True(t, ok)
	s.endpoint = srv.URL
	return checked{s}
}

func TestResendSendsTheKeyAndBothParts(t *testing.T) {
	var header http.Header
	var body map[string]string
	s := resendAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Clone()
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, _ = io.WriteString(w, `{"id":"49a3999c"}`)
	})
	got := s.Send(context.Background(), hello)
	assert.Equal(t, Result{Outcome: outbound.Delivered, ProviderID: "49a3999c"}, got)
	assert.Equal(t, "key-1", header.Get("Idempotency-Key"))
	assert.Equal(t, "Bearer "+resendKey, header.Get("Authorization"))
	assert.Equal(t, map[string]string{"from": "shop@mail.test", "to": "ada@mail.test", "subject": "Hello", "html": "<p>Hi</p>", "text": "Hi"}, body)
}

func TestResendAnswers(t *testing.T) {
	cases := []struct {
		status  int
		name    string
		outcome outbound.Outcome
		reason  string
	}{
		{429, "rate_limit_exceeded", outbound.Retry, "429"},
		{429, "daily_quota_exceeded", outbound.Retry, "daily sending quota"},
		{429, "monthly_quota_exceeded", outbound.Retry, "monthly sending quota"},
		{408, "", outbound.Retry, "408"},
		{500, "application_error", outbound.Retry, "500"},
		{503, "service_unavailable", outbound.Retry, "503"},
		{401, "validation_error", outbound.Final, "401"},
		{403, "validation_error", outbound.Final, "403"},
		{422, "missing_required_field", outbound.Final, "422"},
		{400, "invalid_idempotency_key", outbound.Final, "400"},
		{409, "concurrent_idempotent_requests", outbound.Retry, "409"},
		{409, "resource_locked", outbound.Retry, "409"},
		{409, "invalid_idempotent_request", outbound.Final, "409"},
		{302, "", outbound.Final, "302"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := resendAgainst(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(c.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"name": c.name, "message": "nope"})
			})
			got := s.Send(context.Background(), hello)
			assert.Equal(t, c.outcome, got.Outcome)
			assert.Contains(t, got.Reason, c.reason)
			assert.Empty(t, got.ProviderID)
		})
	}
}

func TestResendHonoursRetryAfter(t *testing.T) {
	for _, status := range []int{429, 503} {
		s := resendAgainst(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(status)
		})
		assert.Equal(t, 7*time.Second, s.Send(context.Background(), hello).RetryAfter, status)
	}
}

func TestResendReasonIsShortAndHoldsNoKey(t *testing.T) {
	logs := captureLogs(t)
	s := resendAgainst(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(403)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "key " + resendKey + " is bad\r\n" + strings.Repeat("long ", 200)})
	})
	got := s.Send(context.Background(), hello)
	assert.Contains(t, got.Reason, "key [hidden] is bad")
	assert.NotContains(t, got.Reason, resendKey)
	assert.NotContains(t, got.Reason, "\n")
	assert.Less(t, len(got.Reason), 300)
	assert.NotContains(t, logs.String(), resendKey)
}

func TestResendRawBodyIsNotShown(t *testing.T) {
	s := resendAgainst(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(502)
		_, _ = io.WriteString(w, "<html>internal-host-7 exploded</html>")
	})
	got := s.Send(context.Background(), hello)
	assert.Equal(t, outbound.Retry, got.Outcome)
	assert.NotContains(t, got.Reason, "internal-host-7")
}

func TestResendTimeoutAndNoConnectionRetry(t *testing.T) {
	release := make(chan struct{})
	slow := resendAgainst(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	got := slow.Send(ctx, hello)
	assert.Equal(t, Result{Outcome: outbound.Retry, Reason: "the mail provider did not answer in time"}, got)

	gone := resendAgainst(t, func(http.ResponseWriter, *http.Request) {}).(checked).next.(*resendSender)
	gone.endpoint = "http://127.0.0.1:1"
	got = checked{gone}.Send(context.Background(), hello)
	assert.Equal(t, Result{Outcome: outbound.Retry, Reason: "the mail provider could not be reached"}, got)
}
