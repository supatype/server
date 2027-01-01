// Package mailsend sends one email through the project's own mail account and says how it went,
// in the shape of outbound.Result, so a caller that owns a retry schedule knows what to do next.
//
// Sign-in mail does not come through here. It uses mailer.Client, which reports only an error and
// drops mail silently when nothing is configured. Here a missing account is a failure.
package mailsend

import (
	"context"
	"net/mail"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/supatype/server/internal/auth/mailer/consoleclient"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/outbound"
)

// SendTimeout bounds one send. A caller's earlier deadline still applies.
const SendTimeout = 30 * time.Second

// maxKey is the longest idempotency key Resend accepts.
const maxKey = 256

// messageType names this mail where a configured SMTP header asks for $messageType.
const messageType = "record_email"

const noAccount = "no mail account is set up"

// Message is one email to one person.
type Message struct {
	To      string
	Subject string
	HTML    string
	Text    string
	// IdempotencyKey names this email and stays the same across attempts.
	IdempotencyKey string
}

// Result is what one attempt came to. Reason is safe to show the project's owner. ProviderID is
// the provider's id for the message; for SMTP it is the Message-ID the email was sent with.
type Result struct {
	Outcome    outbound.Outcome
	ProviderID string
	Reason     string
	RetryAfter time.Duration
}

// Sender makes one attempt. The caller owns the retry schedule and the state.
//
// Only Resend removes duplicates, by the idempotency key, for 24 hours. SMTP and SES cannot: if an
// attempt is delivered and its result is lost, sending the same Message again sends a second email.
type Sender interface {
	Send(ctx context.Context, m Message) Result
}

// FromConfig returns the Sender for the account sign-in mail is configured with. It is never nil:
// where there is no usable account, every send is a final failure.
//
// ownAccount says the configured account belongs to the project. The configuration alone cannot tell:
// a hosted project with no account of its own can carry the platform's settings, and that shared
// sender must never send this mail. SUPATYPE_MAILER_WORDING_LOCKED marks some of those projects, not
// all, so a caller that does not know passes false.
func FromConfig(cfg *conf.GlobalConfiguration, ownAccount bool) Sender {
	if !ownAccount || cfg.Mailer.WordingLocked {
		return checked{unavailable{}}
	}
	return checked{account(cfg)}
}

func account(cfg *conf.GlobalConfiguration) Sender {
	switch cfg.Mailer.MailerProvider {
	case "console":
		if cfg.IsDevMode() {
			return console{}
		}
		return unavailable{}
	case "resend":
		return resendFromConfig(cfg)
	case "ses":
		return sesFromConfig(cfg)
	default: // "" or "smtp", and anything else, as for sign-in mail
		return smtpFromConfig(cfg)
	}
}

// checked refuses a message before it reaches an account.
type checked struct{ next Sender }

func (c checked) Send(ctx context.Context, m Message) Result {
	if reason := refusal(m); reason != "" {
		return final(reason)
	}
	ctx, cancel := context.WithTimeout(ctx, SendTimeout)
	defer cancel()
	return c.next.Send(ctx, m)
}

type unavailable struct{}

func (unavailable) Send(context.Context, Message) Result { return final(noAccount) }

// console logs the email and counts it as delivered. It is reached in dev mode only.
type console struct{}

func (console) Send(ctx context.Context, m Message) Result {
	if err := consoleclient.New(true).Mail(ctx, m.To, m.Subject, m.HTML, nil, messageType); err != nil {
		return retry("the email could not be logged")
	}
	return Result{Outcome: outbound.Delivered}
}

// refusal says why m cannot be sent by any account, or returns "".
func refusal(m Message) string {
	addr, err := mail.ParseAddress(m.To)
	switch {
	case !oneLine(m.To), err != nil, addr.Address != m.To:
		return "the address is not a single email address"
	case !oneLine(m.Subject):
		return "the subject holds a line break or a control character"
	case strings.TrimSpace(m.IdempotencyKey) == "", len(m.IdempotencyKey) > maxKey, !oneLine(m.IdempotencyKey):
		return "the email has no usable idempotency key"
	}
	return ""
}

// oneLine reports whether s is valid text with no line break or control character.
func oneLine(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	})
}

func final(reason string) Result { return Result{Outcome: outbound.Final, Reason: reason} }

func retry(reason string) Result { return Result{Outcome: outbound.Retry, Reason: reason} }
