package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	firstHookSecret  = "v1,whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	secondHookSecret = "v1,whsec_c2Vjb25kLXNlY3JldC1mb3ItdGhlLXJlbG9hZA=="

	hookPayload = `{"user":{"id":"00000000-0000-0000-0000-000000000000","email":"team@example.com"},` +
		`"email_data":{"email_action_type":"signup","site_url":"http://localhost:9999",` +
		`"token":"123456","token_hash":"h"}}`
)

// hookSettings is what one version of the watched file says.
type hookSettings struct {
	enabled    bool
	secret     string
	authorized string
	limit      int
}

// reloadingServer is a running server whose settings change through its watch
// directory, as a platform changes them.
type reloadingServer struct {
	t       *testing.T
	file    string
	handler http.Handler
}

func (s *reloadingServer) write(cfg hookSettings) {
	s.t.Helper()
	body := fmt.Sprintf("SUPATYPE_HOOK_SEND_EMAIL_ENABLED=%v\n"+
		"SUPATYPE_HOOK_SEND_EMAIL_SECRETS=%s\n"+
		"SUPATYPE_EXTERNAL_EMAIL_AUTHORIZED_ADDRESSES=%s\n"+
		"SUPATYPE_RATE_LIMIT_EMAIL_SENT=%d\n",
		cfg.enabled, cfg.secret, cfg.authorized, cfg.limit)
	if err := os.WriteFile(s.file, []byte(body), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func startReloadingServer(t *testing.T, first hookSettings) *reloadingServer {
	t.Helper()
	requireAuthEnvironment(t)
	// Set so that what the file overrides is put back after the test.
	for _, name := range []string{
		"SUPATYPE_HOOK_SEND_EMAIL_ENABLED", "SUPATYPE_HOOK_SEND_EMAIL_SECRETS",
		"SUPATYPE_EXTERNAL_EMAIL_AUTHORIZED_ADDRESSES", "SUPATYPE_RATE_LIMIT_EMAIL_SENT",
	} {
		t.Setenv(name, "")
		_ = os.Unsetenv(name)
	}
	t.Setenv("SUPATYPE_HOOK_SEND_EMAIL_URI", "http://localhost:9999/internal/v0hooks/send-email")
	t.Setenv("SUPATYPE_RELOADING_GRACE_PERIOD_INTERVAL", "100ms")
	// No functions worker: it has no part here.
	t.Setenv("SUPATYPE_DENO_PATH", "")

	dir := t.TempDir()
	s := &reloadingServer{t: t, file: filepath.Join(dir, "hook.env")}
	s.write(first)
	previous := WatchDir
	t.Cleanup(func() { WatchDir = previous })
	WatchDir = dir

	ctx, cancel := context.WithCancel(context.Background())
	handler, drain, err := New(ctx)
	if err != nil {
		cancel()
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		drain()
	})
	s.handler = handler
	return s
}

func (s *reloadingServer) deliver(secret string) int {
	s.t.Helper()
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, signedRequest(s.t, secret[len("v1,"):], []byte(hookPayload)))
	return rec.Code
}

// answers waits for the reload to make a delivery signed with secret answer want.
func (s *reloadingServer) answers(secret string, want int, when string) {
	s.t.Helper()
	got := 0
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		if got = s.deliver(secret); got == want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	s.t.Fatalf("%s: status = %d, want %d", when, got, want)
}

// The receiver goes by the settings in force now, not those the process started with.
func TestAReloadChangesTheSendEmailHookReceiver(t *testing.T) {
	on := hookSettings{enabled: true, secret: firstHookSecret, limit: 1000}
	s := startReloadingServer(t, on)
	s.answers(firstHookSecret, http.StatusNoContent, "as started")

	rotated := on
	rotated.secret = secondHookSecret
	s.write(rotated)
	s.answers(secondHookSecret, http.StatusNoContent, "after the secret changed")
	s.answers(firstHookSecret, http.StatusUnauthorized, "with the replaced secret")

	listed := rotated
	listed.authorized = "someone-else@example.com"
	s.write(listed)
	s.answers(secondHookSecret, http.StatusBadRequest, "after the authorized list changed")

	limited := rotated
	limited.limit = 0
	s.write(limited)
	s.answers(secondHookSecret, http.StatusTooManyRequests, "after sending was limited to none")

	off := rotated
	off.enabled = false
	s.write(off)
	s.answers(secondHookSecret, http.StatusNotFound, "after the hook was turned off")
}

func TestAReloadTurnsOnTheSendEmailHookReceiver(t *testing.T) {
	off := hookSettings{secret: firstHookSecret, limit: 1000}
	s := startReloadingServer(t, off)
	s.answers(firstHookSecret, http.StatusNotFound, "with the hook off")

	on := off
	on.enabled = true
	s.write(on)
	s.answers(firstHookSecret, http.StatusNoContent, "after the hook was turned on")
}
