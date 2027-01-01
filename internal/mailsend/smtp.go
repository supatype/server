package mailsend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/supatype/server/internal/auth/mailer/templatemailer"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/outbound"
	"gopkg.in/gomail.v2"
)

// mayHaveArrived is why a send lost after the whole message left is not retried.
const mayHaveArrived = "the mail server did not confirm the email, which may have been sent. " +
	"It is not retried, to avoid sending it twice"

// smtpSender speaks SMTP itself because gomail's dialer takes no context and sets no deadline
// after connecting. gomail still builds the message. SMTP has no idempotency key.
type smtpSender struct {
	host     string
	port     int
	user     string
	pass     string
	from     string // the From header
	envelope string // the bare sender address
	hello    string
	headers  map[string][]string
}

func smtpFromConfig(cfg *conf.GlobalConfiguration) Sender {
	from, err := mail.ParseAddress(cfg.SMTP.FromAddress())
	if cfg.SMTP.Host == "" || cfg.SMTP.Port <= 0 || err != nil {
		return checked{unavailable{}}
	}
	s := &smtpSender{
		host: cfg.SMTP.Host, port: cfg.SMTP.Port, user: cfg.SMTP.User, pass: cfg.SMTP.Pass,
		from: cfg.SMTP.FromAddress(), envelope: from.Address,
		headers: new(templatemailer.Mailer).Headers(cfg, messageType),
	}
	if u, err := url.Parse(cfg.API.ExternalURL); err == nil {
		s.hello = u.Hostname()
	}
	return checked{s}
}

// Send classifies by the server's code: 4xx is retried and 5xx is final, as is a lost connection
// once the server has the whole message.
func (s *smtpSender) Send(ctx context.Context, m Message) Result {
	id := s.messageID(m.IdempotencyKey)
	raw, err := s.compose(m, id)
	if err != nil {
		return final("the email could not be built")
	}
	client, closeConn, err := s.connect(ctx)
	if err != nil {
		return s.failed(ctx, err)
	}
	defer closeConn()
	data, err := s.open(client, m.To)
	if err != nil {
		return s.failed(ctx, err)
	}
	// A failed write leaves the message unterminated, so the server discards it.
	if _, err := data.Write(raw); err != nil {
		return s.failed(ctx, err)
	}
	if err := data.Close(); err != nil {
		return s.unconfirmed(ctx, err)
	}
	_ = client.Quit()
	return Result{Outcome: outbound.Delivered, ProviderID: id}
}

// messageID is the same for every attempt at one email, which lets some mail apps hide a repeat.
func (s *smtpSender) messageID(key string) string {
	sum := sha256.Sum256([]byte(key))
	_, domain, _ := strings.Cut(s.envelope, "@")
	return "<" + hex.EncodeToString(sum[:16]) + "@" + domain + ">"
}

func (s *smtpSender) compose(m Message, id string) ([]byte, error) {
	msg := gomail.NewMessage()
	msg.SetHeader("From", s.from)
	for name, values := range s.headers {
		msg.SetHeader(name, values...)
	}
	// Set after the configured headers, so that none of them changes who gets the email or its id.
	msg.SetHeader("Message-ID", id)
	msg.SetHeader("To", m.To)
	msg.SetHeader("Subject", m.Subject)
	switch {
	case m.Text == "":
		msg.SetBody("text/html", m.HTML)
	case m.HTML == "":
		msg.SetBody("text/plain", m.Text)
	default:
		msg.SetBody("text/plain", m.Text)
		msg.AddAlternative("text/html", m.HTML)
	}
	var buf bytes.Buffer
	_, err := msg.WriteTo(&buf)
	return buf.Bytes(), err
}

// connect dials, secures and signs in. The context's deadline and cancellation cover the whole
// conversation, not only the dial.
func (s *smtpSender) connect(ctx context.Context) (*smtp.Client, func(), error) {
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", net.JoinHostPort(s.host, strconv.Itoa(s.port)))
	if err != nil {
		return nil, nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	closeConn := func() { stop(); _ = conn.Close() }
	client, err := s.greet(conn)
	if err != nil {
		closeConn()
		return nil, nil, err
	}
	return client, closeConn, nil
}

// greet does what gomail's dialer does: TLS from the start on 465 and STARTTLS where offered.
func (s *smtpSender) greet(conn net.Conn) (*smtp.Client, error) {
	tlsConfig := &tls.Config{ServerName: s.host, MinVersion: tls.VersionTLS12}
	if s.port == 465 {
		conn = tls.Client(conn, tlsConfig)
	}
	client, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return nil, err
	}
	if s.hello != "" {
		if err := client.Hello(s.hello); err != nil {
			return nil, err
		}
	}
	if offered, _ := client.Extension("STARTTLS"); offered && s.port != 465 {
		if err := client.StartTLS(tlsConfig); err != nil {
			return nil, err
		}
	}
	return client, s.signIn(client)
}

func (s *smtpSender) signIn(client *smtp.Client) error {
	offered, mechanisms := client.Extension("AUTH")
	if s.user == "" || !offered {
		return nil
	}
	switch {
	case strings.Contains(mechanisms, "CRAM-MD5"):
		return client.Auth(smtp.CRAMMD5Auth(s.user, s.pass))
	case strings.Contains(mechanisms, "LOGIN") && !strings.Contains(mechanisms, "PLAIN"):
		return client.Auth(&loginAuth{user: s.user, pass: s.pass, host: s.host})
	}
	return client.Auth(smtp.PlainAuth("", s.user, s.pass, s.host))
}

// open names the sender and the recipient and starts the message.
func (s *smtpSender) open(client *smtp.Client, to string) (io.WriteCloser, error) {
	if err := client.Mail(s.envelope); err != nil {
		return nil, err
	}
	if err := client.Rcpt(to); err != nil {
		return nil, err
	}
	return client.Data()
}

// failed classifies a failure before the server had the whole message.
func (s *smtpSender) failed(ctx context.Context, err error) Result {
	var reply *textproto.Error
	if errors.As(err, &reply) {
		what := "the mail server answered " + strconv.Itoa(reply.Code)
		res := final(answered(what, reply.Msg, s.secrets()))
		if reply.Code < 500 {
			res.Outcome = outbound.Retry
		}
		return res
	}
	if err.Error() == errInsecureLogin.Error() {
		return final("the mail server offers no encrypted connection to sign in over")
	}
	return retry(unanswered(ctx, err, "the mail server"))
}

// unconfirmed classifies a failure after the whole message left. An answer from the server is
// trusted. Silence is final: a retry could send a copy on every attempt, and a failure the owner
// can see and resend loses nothing.
func (s *smtpSender) unconfirmed(ctx context.Context, err error) Result {
	var reply *textproto.Error
	if !errors.As(err, &reply) {
		return final(mayHaveArrived)
	}
	if reply.Code >= 200 && reply.Code < 300 {
		return Result{Outcome: outbound.Delivered}
	}
	return s.failed(ctx, err)
}

// secrets lists the password as itself and as a server might echo it back.
func (s *smtpSender) secrets() []string {
	if s.pass == "" {
		return nil
	}
	encode := base64.StdEncoding.EncodeToString
	return []string{s.pass, encode([]byte(s.pass)), encode([]byte("\x00" + s.user + "\x00" + s.pass))}
}
