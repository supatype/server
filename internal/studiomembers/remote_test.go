package studiomembers

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

const testToken = "per-project-token-abc123"

// controlPlane answers every call with body and status, counting calls and keeping the
// last request's bearer and query.
type controlPlane struct {
	srv    *httptest.Server
	calls  atomic.Int32
	bearer atomic.Value
	userID atomic.Value
}

func newControlPlane(t *testing.T, status int, body string) *controlPlane {
	t.Helper()
	cp := &controlPlane{}
	cp.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cp.calls.Add(1)
		cp.bearer.Store(r.Header.Get("Authorization"))
		cp.userID.Store(r.URL.Query().Get("user_id"))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(cp.srv.Close)
	return cp
}

func TestRemoteGivesTheRoleAndSendsTheBearer(t *testing.T) {
	cp := newControlPlane(t, 200, `{"role":"admin"}`)
	role, ok := NewRemoteRoles(cp.srv.URL, testToken).Lookup("user-1")
	if !ok || role != "admin" {
		t.Fatalf("got %q %v", role, ok)
	}
	if got := cp.bearer.Load(); got != "Bearer "+testToken {
		t.Errorf("authorization %v", got)
	}
	if got := cp.userID.Load(); got != "user-1" {
		t.Errorf("user_id %v", got)
	}
}

func TestRemoteGivesNoRoleOnNullAndOnFailure(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(remoteTimeout + 500*time.Millisecond)
	}))
	defer slow.Close()
	cases := map[string]string{
		"null":      newControlPlane(t, 200, `{"role":null}`).srv.URL,
		"500":       newControlPlane(t, 500, `{"role":"admin"}`).srv.URL,
		"401":       newControlPlane(t, 401, `{"role":"admin"}`).srv.URL,
		"not json":  newControlPlane(t, 200, `nope`).srv.URL,
		"empty":     newControlPlane(t, 200, `{"role":""}`).srv.URL,
		"timeout":   slow.URL,
		"unreached": "http://127.0.0.1:1",
	}
	for name, u := range cases {
		if role, ok := NewRemoteRoles(u, testToken).Lookup("user-1"); ok || role != "" {
			t.Errorf("%s: got %q %v, want no role", name, role, ok)
		}
	}
}

func TestRemoteCachesAnswersBothWays(t *testing.T) {
	for name, body := range map[string]string{"positive": `{"role":"viewer"}`, "negative": `{"role":null}`} {
		cp := newControlPlane(t, 200, body)
		r := NewRemoteRoles(cp.srv.URL, testToken)
		r.Lookup("user-1")
		r.Lookup("user-1")
		if n := cp.calls.Load(); n != 1 {
			t.Errorf("%s: %d calls, want 1", name, n)
		}
		r.Lookup("user-2")
		if n := cp.calls.Load(); n != 2 {
			t.Errorf("%s: another user shared the entry (%d calls)", name, n)
		}
	}
}

func TestRemoteCacheExpiresAfterThirtySeconds(t *testing.T) {
	cp := newControlPlane(t, 200, `{"role":"viewer"}`)
	r := NewRemoteRoles(cp.srv.URL, testToken)
	now := time.Now()
	r.now = func() time.Time { return now }
	r.Lookup("user-1")
	now = now.Add(remoteTTL - time.Second)
	r.Lookup("user-1")
	if cp.calls.Load() != 1 {
		t.Fatal("asked again inside the TTL")
	}
	now = now.Add(2 * time.Second)
	r.Lookup("user-1")
	if cp.calls.Load() != 2 {
		t.Fatal("did not ask again after the TTL")
	}
}

func TestRemoteDoesNotCacheFailures(t *testing.T) {
	cp := newControlPlane(t, 503, ``)
	r := NewRemoteRoles(cp.srv.URL, testToken)
	r.Lookup("user-1")
	r.Lookup("user-1")
	if cp.calls.Load() != 2 {
		t.Fatalf("a failure was cached (%d calls)", cp.calls.Load())
	}
}

func TestRemoteCacheIsBounded(t *testing.T) {
	cp := newControlPlane(t, 200, `{"role":null}`)
	r := NewRemoteRoles(cp.srv.URL, testToken)
	for i := 0; i < remoteMaxEntries+50; i++ {
		r.store("u"+strconv.Itoa(i), "")
	}
	if len(r.cache) > remoteMaxEntries {
		t.Fatalf("cache grew to %d", len(r.cache))
	}
}

func TestRemoteNeverLogsTheToken(t *testing.T) {
	var buf bytes.Buffer
	prev := logrus.StandardLogger().Out
	logrus.SetOutput(&buf)
	defer logrus.SetOutput(prev)

	cp := newControlPlane(t, 500, `boom`)
	NewRemoteRoles(cp.srv.URL, testToken).Lookup("user-1")
	NewRemoteRoles("http://127.0.0.1:1", testToken).Lookup("user-1")
	if buf.Len() == 0 {
		t.Fatal("failure was not logged")
	}
	if bytes.Contains(buf.Bytes(), []byte(testToken)) {
		t.Fatalf("the token reached the log: %s", buf.String())
	}
}

func TestLocalRowWinsAndRemoteIsOnlyAFallback(t *testing.T) {
	cp := newControlPlane(t, 200, `{"role":"admin"}`)
	remote := NewRemoteRoles(cp.srv.URL, testToken)

	withRow := WithFallback(func(string) (string, bool) { return "viewer", true }, remote.Lookup)
	if role, ok := withRow("user-1"); !ok || role != "viewer" {
		t.Fatalf("row did not win: %q %v", role, ok)
	}
	if cp.calls.Load() != 0 {
		t.Fatal("asked the control plane despite a local row")
	}

	noRow := WithFallback(func(string) (string, bool) { return "", false }, remote.Lookup)
	if role, ok := noRow("user-1"); !ok || role != "admin" {
		t.Fatalf("fallback gave %q %v", role, ok)
	}
}

func TestRemoteBlankSubjectIsNeverAsked(t *testing.T) {
	cp := newControlPlane(t, 200, `{"role":"admin"}`)
	if role, ok := NewRemoteRoles(cp.srv.URL, testToken).Lookup("  "); ok || role != "" {
		t.Fatalf("got %q %v", role, ok)
	}
	if cp.calls.Load() != 0 {
		t.Fatal("a blank subject reached the control plane")
	}
}

func TestRemoteEvictionDropsExpiredAnswersBeforeLiveOnes(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	r := NewRemoteRoles("http://control-plane.test", testToken)
	r.now = func() time.Time { return now }
	for i := 0; i < remoteMaxEntries; i++ {
		r.cache["old-"+strconv.Itoa(i)] = remoteAnswer{role: "viewer", expires: now.Add(-time.Second)}
	}
	r.cache["live"] = remoteAnswer{role: "admin", expires: now.Add(time.Hour)}
	r.store("new", "editor")
	if _, kept := r.cache["old-0"]; kept {
		t.Error("an expired answer survived the eviction")
	}
	if r.cache["live"].role != "admin" || r.cache["new"].role != "editor" {
		t.Errorf("a live answer was lost: %v", r.cache)
	}
}

func TestRemoteAppendsTheSubjectToAURLThatAlreadyHasAQuery(t *testing.T) {
	cp := newControlPlane(t, 200, `{"role":"viewer"}`)
	role, ok := NewRemoteRoles(cp.srv.URL+"/roles?project=p1", testToken).Lookup("user-1")
	if !ok || role != "viewer" || cp.userID.Load() != "user-1" {
		t.Fatalf("got %q %v, user_id %v", role, ok, cp.userID.Load())
	}
}

func TestRemoteDeniesWhenTheRequestCannotBeBuilt(t *testing.T) {
	r := NewRemoteRoles("http://control-plane.test/\x7f", testToken)
	if role, ok := r.Lookup("user-1"); ok || role != "" {
		t.Fatalf("got %q %v, want no role", role, ok)
	}
}
