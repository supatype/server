package mailsend

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/outbound"
)

var hello = Message{To: "ada@mail.test", Subject: "Hello", HTML: "<p>Hi</p>", Text: "Hi", IdempotencyKey: "key-1"}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := logrus.StandardLogger().Out
	logrus.SetOutput(&buf)
	t.Cleanup(func() { logrus.SetOutput(old) })
	return &buf
}

func resendConfig(key, from string) *conf.GlobalConfiguration {
	cfg := &conf.GlobalConfiguration{}
	cfg.Mailer.MailerProvider = "resend"
	cfg.Mailer.ResendAPIKey = key
	cfg.Mailer.ResendFrom = from
	return cfg
}

func TestNoAccountIsAFinalFailure(t *testing.T) {
	sesHalfKey := &conf.GlobalConfiguration{}
	sesHalfKey.Mailer.MailerProvider = "ses"
	sesHalfKey.Mailer.SESFrom = "shop@mail.test"
	sesHalfKey.Mailer.SESAccessKeyID = "AKIA"
	sesNoFrom := &conf.GlobalConfiguration{}
	sesNoFrom.Mailer.MailerProvider = "ses"
	console := &conf.GlobalConfiguration{}
	console.Mailer.MailerProvider = "console"
	noFrom := &conf.GlobalConfiguration{}
	noFrom.SMTP.Host, noFrom.SMTP.Port = "127.0.0.1", 25
	require.NoError(t, noFrom.SMTP.Validate())
	shared := resendConfig("re_key", "shop@mail.test")
	shared.Mailer.WordingLocked = true

	for name, cfg := range map[string]*conf.GlobalConfiguration{
		"nothing configured":           {},
		"nothing configured in dev":    {Mode: "dev"},
		"resend without a key":         resendConfig("", "shop@mail.test"),
		"resend without a sender":      resendConfig("re_key", ""),
		"ses without a sender":         sesNoFrom,
		"ses with half a key":          sesHalfKey,
		"smtp without a sender":        noFrom,
		"console outside dev":          console,
		"the platform's shared sender": shared,
	} {
		t.Run(name, func(t *testing.T) {
			got := FromConfig(cfg, true).Send(context.Background(), hello)
			assert.Equal(t, Result{Outcome: outbound.Final, Reason: "no mail account is set up"}, got)
		})
	}
}

func TestAnAccountNotKnownToBeTheProjectsOwnSendsNothing(t *testing.T) {
	logs := captureLogs(t)
	cfg := &conf.GlobalConfiguration{Mode: "dev"}
	cfg.Mailer.MailerProvider = "console"
	got := FromConfig(cfg, false).Send(context.Background(), hello)
	assert.Equal(t, Result{Outcome: outbound.Final, Reason: "no mail account is set up"}, got)
	assert.Empty(t, logs.String())
}

func TestConsoleInDevModeCountsAsDelivered(t *testing.T) {
	logs := captureLogs(t)
	cfg := &conf.GlobalConfiguration{Mode: "dev"}
	cfg.Mailer.MailerProvider = "console"
	got := FromConfig(cfg, true).Send(context.Background(), hello)
	assert.Equal(t, Result{Outcome: outbound.Delivered}, got)
	assert.Contains(t, logs.String(), "ada@mail.test")
}

func TestAMessageThatCouldInjectIsRefused(t *testing.T) {
	cases := map[string]func(*Message){
		"no address":               func(m *Message) { m.To = "" },
		"not an address":           func(m *Message) { m.To = "ada" },
		"two addresses":            func(m *Message) { m.To = "ada@mail.test, eve@mail.test" },
		"a display name":           func(m *Message) { m.To = "Ada <ada@mail.test>" },
		"a group":                  func(m *Message) { m.To = "all: ada@mail.test, eve@mail.test;" },
		"a header in the address":  func(m *Message) { m.To = "ada@mail.test\r\nBcc: eve@mail.test" },
		"a trailing newline":       func(m *Message) { m.To = "ada@mail.test\n" },
		"a header in the subject":  func(m *Message) { m.Subject = "Hi\r\nBcc: eve@mail.test" },
		"a bare return":            func(m *Message) { m.Subject = "Hi\rthere" },
		"a tab":                    func(m *Message) { m.Subject = "Hi\tthere" },
		"a null":                   func(m *Message) { m.Subject = "Hi\x00" },
		"a unicode line separator": func(m *Message) { m.Subject = "Hi\u2028there" },
		"a next line control":      func(m *Message) { m.Subject = "Hi\u0085there" },
		"broken utf-8":             func(m *Message) { m.Subject = "Hi\xff" },
		"no key":                   func(m *Message) { m.IdempotencyKey = "" },
		"a blank key":              func(m *Message) { m.IdempotencyKey = "  " },
		"a header in the key":      func(m *Message) { m.IdempotencyKey = "k\r\nBcc: eve@mail.test" },
		"a key that is too long":   func(m *Message) { m.IdempotencyKey = strings.Repeat("k", 257) },
	}
	cfg := &conf.GlobalConfiguration{Mode: "dev"}
	cfg.Mailer.MailerProvider = "console"
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			msg := hello
			spoil(&msg)
			got := FromConfig(cfg, true).Send(context.Background(), msg)
			assert.Equal(t, outbound.Final, got.Outcome)
			assert.NotEmpty(t, got.Reason)
			assert.NotContains(t, got.Reason, "eve@")
		})
	}
}
