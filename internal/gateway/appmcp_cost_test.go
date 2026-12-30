package gateway

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/supatype/server/internal/jwtsecret"
)

// What a call may not cost the gateway, which runs in a container of 64 MiB and a fraction of a CPU.

func TestAnAnswerWithNoTokenInItIsNotCopied(t *testing.T) {
	token := "eyJ" + strings.Repeat("abc.", 150)
	answer := []byte(`{"rows":"` + strings.Repeat("eyJust some text, ", 5000) + `"}`)
	if n := testing.AllocsPerRun(20, func() { redactAnswer(answer, token, false) }); n != 0 {
		t.Errorf("%.0f allocations for an answer with nothing to take out", n)
	}
	if got := redactAnswer([]byte("a "+token+" b"), token, false); string(got) != "a [redacted] b" {
		t.Errorf("redacted to %q", got)
	}
}

// The token's signature is checked before the body is read. The rest of the call goes by that check, for as
// long as the token is in force.
func TestATokenIsCheckedOnceForACallWithABody(t *testing.T) {
	r := newLineRig(t, lineManifest())
	bearer := signApp(t, appClaims())
	req := httptest.NewRequest(http.MethodPost, "/rest/v1/task", strings.NewReader("{}"))
	proven(bearer, testMCPKey, "{}")(req)
	held, release, ok := r.mcp.holdBody(httptest.NewRecorder(), req)
	if !ok {
		t.Fatal("refused")
	}
	defer release()
	r.mcp.verify = jwtsecret.Set{} // nothing verifies from here on
	if caller, ref := r.mcp.authenticate(held, bearer); ref != nil || caller.sub != "user-1" {
		t.Errorf("checked again: %+v", ref)
	}
	if _, ref := r.mcp.authenticate(held, signApp(t, appClaims(withClaim("sub", "other")))); ref == nil {
		t.Error("another token went by the check of this one")
	}
	r.mcp.now = func() time.Time { return time.Now().Add(time.Hour) }
	if _, ref := r.mcp.authenticate(held, bearer); ref == nil {
		t.Error("a token that ran out while the call waited is still good")
	}
}

// A project with many function tools running at once must not connect to the worker anew for each.
func TestFunctionToolsReuseTheirConnections(t *testing.T) {
	var opened atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, "{}")
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	client := newToolHTTPClient()
	const at = 12
	for range 5 {
		var wg sync.WaitGroup
		for range at {
			wg.Go(func() {
				resp, err := client.Get(srv.URL)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			})
		}
		wg.Wait()
	}
	if n := opened.Load(); n > at+2 {
		t.Errorf("%d connections for %d calls at a time", n, at)
	}
}
