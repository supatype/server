package mailsend

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/outbound"
)

const smtpPass = "smtp-secret-789"

// fakeSMTP answers each command from replies, keyed by its verb ("greet" for the banner and "body"
// for the reply after the message). "drop" closes the connection and "hang" never answers.
type fakeSMTP struct {
	replies map[string]string
	auth    string

	mu       sync.Mutex
	commands []string
	body     string
}

func (f *fakeSMTP) serve(conn net.Conn, done <-chan struct{}) {
	defer func() { _ = conn.Close() }()
	r := textproto.NewReader(bufio.NewReader(conn))
	if !f.answer(conn, "greet", "220 fake", done) {
		return
	}
	for {
		line, err := r.ReadLine()
		if err != nil {
			return
		}
		f.record(line, "")
		verb, _, _ := strings.Cut(line, " ")
		if !f.handle(conn, r, strings.ToUpper(verb), done) {
			return
		}
	}
}

func (f *fakeSMTP) handle(conn net.Conn, r *textproto.Reader, verb string, done <-chan struct{}) bool {
	switch verb {
	case "EHLO":
		return f.answer(conn, verb, "250-fake\r\n250 AUTH "+f.auth, done)
	case "AUTH":
		return f.answer(conn, verb, "235 ok", done)
	case "DATA":
		if !f.answer(conn, verb, "354 go", done) {
			return false
		}
		b, err := r.ReadDotBytes()
		if err != nil {
			return false
		}
		f.record("", string(b))
		return f.answer(conn, "body", "250 queued", done)
	case "QUIT":
		return f.answer(conn, verb, "221 bye", done)
	}
	return f.answer(conn, verb, "250 ok", done)
}

func (f *fakeSMTP) answer(conn net.Conn, key, standard string, done <-chan struct{}) bool {
	reply, ok := f.replies[key]
	if !ok {
		reply = standard
	}
	switch reply {
	case "drop":
		return false
	case "hang":
		<-done
		return false
	}
	_, err := io.WriteString(conn, reply+"\r\n")
	return err == nil
}

func (f *fakeSMTP) record(command, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if command != "" {
		f.commands = append(f.commands, command)
	}
	f.body += body
}

func (f *fakeSMTP) seen() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.commands, "\n"), f.body
}

func smtpConfig(t *testing.T, port int) *conf.GlobalConfiguration {
	t.Helper()
	cfg := &conf.GlobalConfiguration{}
	cfg.API.ExternalURL = "https://api.mail.test"
	cfg.SMTP.Host, cfg.SMTP.Port = "127.0.0.1", port
	cfg.SMTP.User, cfg.SMTP.Pass = "mailer", smtpPass
	cfg.SMTP.AdminEmail, cfg.SMTP.SenderName = "shop@mail.test", "The Shop"
	cfg.SMTP.Headers = `{"X-Kind":["$messageType"]}`
	require.NoError(t, cfg.SMTP.Validate())
	return cfg
}

func smtpAgainst(t *testing.T, f *fakeSMTP) Sender {
	t.Helper()
	if f.auth == "" {
		f.auth = "PLAIN"
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan struct{})
	t.Cleanup(func() { close(done); _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn, done)
		}
	}()
	return FromConfig(smtpConfig(t, ln.Addr().(*net.TCPAddr).Port), true)
}

func TestSMTPSendsBothParts(t *testing.T) {
	f := &fakeSMTP{}
	s := smtpAgainst(t, f)
	first := s.Send(context.Background(), hello)
	assert.Equal(t, outbound.Delivered, first.Outcome, first.Reason)
	assert.Regexp(t, `^<[0-9a-f]{32}@mail\.test>$`, first.ProviderID)
	commands, body := f.seen()
	assert.Contains(t, commands, "EHLO api.mail.test")
	assert.Contains(t, commands, "AUTH PLAIN")
	assert.Contains(t, commands, "MAIL FROM:<shop@mail.test>")
	assert.Contains(t, commands, "RCPT TO:<ada@mail.test>")
	for _, want := range []string{
		"multipart/alternative", "text/plain", "text/html", "<p>Hi</p>", "Subject: Hello",
		"Message-ID: " + first.ProviderID, "X-Kind: record_email", "The Shop",
	} {
		assert.Contains(t, body, want)
	}
	assert.Equal(t, first.ProviderID, s.Send(context.Background(), hello).ProviderID)
}

func TestSMTPSignsInWithLOGIN(t *testing.T) {
	f := &fakeSMTP{auth: "LOGIN", replies: map[string]string{"AUTH": "535 5.7.8 bad credentials"}}
	got := smtpAgainst(t, f).Send(context.Background(), hello)
	assert.Equal(t, outbound.Final, got.Outcome)
	commands, _ := f.seen()
	assert.Contains(t, commands, "AUTH LOGIN")
}

func TestSMTPAnswers(t *testing.T) {
	cases := []struct {
		at, reply string
		outcome   outbound.Outcome
	}{
		{"greet", "421 busy", outbound.Retry},
		{"greet", "554 go away", outbound.Final},
		{"greet", "drop", outbound.Retry},
		{"AUTH", "454 try later", outbound.Retry},
		{"AUTH", "535 5.7.8 bad credentials", outbound.Final},
		{"MAIL", "451 later", outbound.Retry},
		{"MAIL", "550 sender refused", outbound.Final},
		{"RCPT", "450 mailbox busy", outbound.Retry},
		{"RCPT", "550 no such user", outbound.Final},
		{"DATA", "452 full", outbound.Retry},
		{"DATA", "554 no", outbound.Final},
		{"DATA", "drop", outbound.Retry},
		{"body", "451 later", outbound.Retry},
		{"body", "552 too big", outbound.Final},
		{"body", "drop", outbound.Final},
		{"QUIT", "drop", outbound.Delivered},
	}
	for _, c := range cases {
		t.Run(c.at+" "+c.reply, func(t *testing.T) {
			got := smtpAgainst(t, &fakeSMTP{replies: map[string]string{c.at: c.reply}}).Send(context.Background(), hello)
			assert.Equal(t, c.outcome, got.Outcome, got.Reason)
			if code, _, ok := strings.Cut(c.reply, " "); ok {
				assert.Contains(t, got.Reason, code)
			}
		})
	}
}

func TestSMTPLostAfterTheMessageSaysItMayHaveArrived(t *testing.T) {
	for _, reply := range []string{"drop", "hang"} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		got := smtpAgainst(t, &fakeSMTP{replies: map[string]string{"body": reply}}).Send(ctx, hello)
		cancel()
		assert.Equal(t, outbound.Final, got.Outcome, reply)
		assert.Contains(t, got.Reason, "may have been sent", reply)
	}
}

func TestSMTPHonoursTheDeadline(t *testing.T) {
	for _, at := range []string{"greet", "EHLO", "AUTH", "RCPT", "DATA"} {
		s := smtpAgainst(t, &fakeSMTP{replies: map[string]string{at: "hang"}})
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		started := time.Now()
		got := s.Send(ctx, hello)
		cancel()
		assert.Less(t, time.Since(started), 3*time.Second, at)
		assert.Equal(t, Result{Outcome: outbound.Retry, Reason: "the mail server did not answer in time"}, got, at)
	}
}

func TestSMTPStopsWhenCancelled(t *testing.T) {
	s := smtpAgainst(t, &fakeSMTP{replies: map[string]string{"RCPT": "hang"}})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	started := time.Now()
	assert.Equal(t, outbound.Retry, s.Send(ctx, hello).Outcome)
	assert.Less(t, time.Since(started), 3*time.Second)
}

func TestSMTPNoConnectionRetries(t *testing.T) {
	got := FromConfig(smtpConfig(t, 1), true).Send(context.Background(), hello)
	assert.Equal(t, Result{Outcome: outbound.Retry, Reason: "the mail server could not be reached"}, got)
}

func TestSMTPSecretsAreNeverShown(t *testing.T) {
	logs := captureLogs(t)
	plain := base64.StdEncoding.EncodeToString([]byte("\x00mailer\x00" + smtpPass))
	encoded := base64.StdEncoding.EncodeToString([]byte(smtpPass))
	reply := "535 rejected " + smtpPass + " " + plain + " " + encoded + " " + strconv.Itoa(1)
	got := smtpAgainst(t, &fakeSMTP{replies: map[string]string{"AUTH": reply}}).Send(context.Background(), hello)
	for _, secret := range []string{smtpPass, plain, encoded} {
		assert.NotContains(t, got.Reason, secret)
		assert.NotContains(t, logs.String(), secret)
	}
	assert.Contains(t, got.Reason, "rejected [hidden]")
}

func TestLOGINSendsNoPasswordInTheClear(t *testing.T) {
	auth := &loginAuth{user: "mailer", pass: smtpPass, host: "smtp.mail.test"}
	_, _, err := auth.Start(&smtp.ServerInfo{Name: "smtp.mail.test", Auth: []string{"LOGIN"}})
	assert.ErrorIs(t, err, errInsecureLogin)
	mechanism, _, err := auth.Start(&smtp.ServerInfo{Name: "smtp.mail.test", TLS: true})
	assert.NoError(t, err)
	assert.Equal(t, "LOGIN", mechanism)
}

func TestSMTPSignInByLOGINFinishes(t *testing.T) {
	encode := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	user, pass := encode("mailer"), encode(smtpPass)
	f := &fakeSMTP{auth: "LOGIN", replies: map[string]string{
		"AUTH":                "334 " + encode("Username:"),
		strings.ToUpper(user): "334 " + encode("Password:"),
		strings.ToUpper(pass): "235 ok",
	}}
	got := smtpAgainst(t, f).Send(context.Background(), hello)
	assert.Equal(t, outbound.Delivered, got.Outcome, got.Reason)
	commands, _ := f.seen()
	assert.Contains(t, commands, "AUTH LOGIN\n"+user+"\n"+pass+"\nMAIL FROM")
}

func TestLOGINAnswersNoOtherPrompt(t *testing.T) {
	answer, err := (&loginAuth{user: "mailer", pass: smtpPass}).Next([]byte("Token:"), true)
	assert.Error(t, err)
	assert.Empty(t, answer)
}

func TestSMTPPrefersCRAMMD5(t *testing.T) {
	f := &fakeSMTP{auth: "PLAIN LOGIN CRAM-MD5", replies: map[string]string{"AUTH": "535 no"}}
	assert.Equal(t, outbound.Final, smtpAgainst(t, f).Send(context.Background(), hello).Outcome)
	commands, _ := f.seen()
	assert.Contains(t, commands, "AUTH CRAM-MD5")
}

func TestSMTPWithoutAUserDoesNotSignIn(t *testing.T) {
	f := &fakeSMTP{}
	s := smtpAgainst(t, f).(checked).next.(*smtpSender)
	s.user, s.pass = "", ""
	assert.Equal(t, outbound.Delivered, s.Send(context.Background(), hello).Outcome)
	commands, _ := f.seen()
	assert.NotContains(t, commands, "AUTH")
	assert.Empty(t, s.secrets())
}

func TestSMTPSendsOnePartWhenThereIsOne(t *testing.T) {
	cases := []struct {
		name, has, hasNot string
		change            func(*Message)
	}{
		{"html only", "text/html", "text/plain", func(m *Message) { m.Text = "" }},
		{"text only", "text/plain", "text/html", func(m *Message) { m.HTML = "" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, m := &fakeSMTP{}, hello
			c.change(&m)
			assert.Equal(t, outbound.Delivered, smtpAgainst(t, f).Send(context.Background(), m).Outcome)
			_, body := f.seen()
			assert.Contains(t, body, "Content-Type: "+c.has)
			assert.NotContains(t, body, c.hasNot)
			assert.NotContains(t, body, "multipart")
		})
	}
}

// A server that offers encryption and then refuses it gets no password over the open connection.
func TestSMTPRefusedEncryptionStopsTheSend(t *testing.T) {
	f := &fakeSMTP{replies: map[string]string{
		"EHLO": "250-fake\r\n250-STARTTLS\r\n250 AUTH PLAIN", "STARTTLS": "454 not now",
	}}
	got := smtpAgainst(t, f).Send(context.Background(), hello)
	assert.Equal(t, outbound.Retry, got.Outcome, got.Reason)
	commands, _ := f.seen()
	assert.NotContains(t, commands, "AUTH")
}

func TestSMTPAnyYesAfterTheMessageIsDelivered(t *testing.T) {
	f := &fakeSMTP{replies: map[string]string{"body": "252 taken"}}
	assert.Equal(t, outbound.Delivered, smtpAgainst(t, f).Send(context.Background(), hello).Outcome)
}

// The standard library's own refusal is matched by its words, so this fails if they change.
func TestSMTPSignInWithoutEncryptionIsFinal(t *testing.T) {
	_, _, err := smtp.PlainAuth("", "mailer", smtpPass, "smtp.mail.test").Start(&smtp.ServerInfo{Name: "smtp.mail.test"})
	require.Error(t, err)
	got := (&smtpSender{pass: smtpPass}).failed(context.Background(), err)
	assert.Equal(t, outbound.Final, got.Outcome)
	assert.Contains(t, got.Reason, "no encrypted connection")
}
