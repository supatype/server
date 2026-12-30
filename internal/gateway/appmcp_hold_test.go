package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/supatype/server/internal/apiconfig"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

// How long a call may hold what others wait for: its turn, and the room for its body.

// atPostgREST serves next as the REST lane does for one app MCP call, and any path but / with no lane.
func atPostgREST(t *testing.T, r *lineRig, next http.HandlerFunc) *httptest.Server {
	t.Helper()
	inLane := dataInTurn(next)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/" {
			next(w, req)
			return
		}
		d := &waitingData{app: r.mcp, caller: appCaller{sub: "user-1"}, from: req, wait: time.Second}
		inLane.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), waitingDataKey{}, d)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A statement may run for as long as the project's plan lets it, and PostgREST does not stop when it is left.
func TestATurnAtPostgRESTIsHeldForAsLongAsItWorks(t *testing.T) {
	r := newLineRig(t, lineManifest())
	limited := make(chan bool, 1)
	srv := atPostgREST(t, r, func(_ http.ResponseWriter, req *http.Request) {
		_, has := req.Context().Deadline()
		limited <- has
	})
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if <-limited {
		t.Error("the call to PostgREST is given up on after a time, and its turn with it")
	}
}

func TestAClientThatStopsReadingLosesItsTurn(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.mcp.line.rest.maxAnswer = 300 * time.Millisecond
	srv := atPostgREST(t, r, func(w http.ResponseWriter, _ *http.Request) {
		for range 64 {
			_, _ = w.Write(make([]byte, 1<<20))
		}
	})
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	running := func() int { n, _, _, _ := r.mcp.line.rest.counts(); return n }
	eventually(t, "the call has its turn", func() bool { return running() == 1 })
	eventually(t, "the turn is given back", func() bool { return running() == 0 })
}

// The limit is on one answer. The connection serves the next request without it.
func TestTheLimitOnAnAnswerDoesNotOutliveIt(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.mcp.line.rest.maxAnswer = 100 * time.Millisecond
	var conns sync.Map
	srv := atPostgREST(t, r, func(w http.ResponseWriter, req *http.Request) {
		conns.Store(req.RemoteAddr, true)
		_, _ = io.WriteString(w, "answer")
	})
	for _, path := range []string{"/", "/other"} {
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if got, err := io.ReadAll(resp.Body); string(got) != "answer" {
			t.Errorf("%s: %q, %v", path, got, err)
		}
		_ = resp.Body.Close()
		time.Sleep(150 * time.Millisecond)
	}
	used := 0
	conns.Range(func(_, _ any) bool { used++; return true })
	if used != 1 {
		t.Errorf("%d connections: the client had to send the second request again on a new one", used)
	}
}

// Stated lengths take room before a byte is sent, so a client that then sends nothing must lose it quickly.
func TestE2EConnectionsThatSendNothingDoNotKeepOthersOut(t *testing.T) {
	s := newLineStack(t, 1, 0)
	s.mcp.bodies = newAppBodies(64<<20, true)
	for i := range 40 {
		conn, err := net.Dial("tcp", strings.TrimPrefix(s.gateway.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		token := signApp(t, appClaims(withClaim("sub", fmt.Sprintf("idle-%d", i%2))))
		_, _ = fmt.Fprintf(conn, "POST /rest/v1/task HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nX-Supatype-Mcp-Proof: x\r\nX-Supatype-App-Line-Wait: 5\r\nContent-Length: %d\r\n\r\n", token, 1<<20)
	}
	time.Sleep(200 * time.Millisecond)
	for name, c := range map[string]struct {
		size int
		most time.Duration
	}{"13 bytes": {13, 500 * time.Millisecond}, "1 MiB": {1 << 20, 4 * time.Second}} {
		start := time.Now()
		if code := s.writeOf(t, "someone", taskOf(c.size)); code != http.StatusOK || time.Since(start) > c.most {
			t.Errorf("%s: %d after %v", name, code, time.Since(start))
		}
	}
}

// writeOf creates a task straight at the gateway, by a caller that waits, and returns the status.
func (s *lineStack) writeOf(t *testing.T, sub string, body []byte) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.gateway.URL+"/rest/v1/task?select=id", nil)
	if err != nil {
		t.Fatal(err)
	}
	patient(proven(signApp(t, appClaims(withClaim("sub", sub))), testMCPKey, string(body)))(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// A write can be refused after its before hook: by what is checked again once it has its turn.
func TestARefusalOnTheSecondCheckSaysTheBeforeHookRan(t *testing.T) {
	off := hookedManifest("beforeChange")
	off.MCPApp.Enabled = false
	for name, change := range map[string]func(*lineRig){
		"the session ended": func(r *lineRig) {
			r.mcp.sessions = func(context.Context, string) error { return studioauth.ErrSessionEnded }
		},
		"the session cannot be read": func(r *lineRig) {
			r.mcp.sessions = func(context.Context, string) error { return errors.New("down") }
		},
		"switched off": func(r *lineRig) { s := &switchedOff{}; s.Store(true); r.mcp.switches = apiconfig.MCPSwitchReader(s) },
		"the app MCP is off": func(r *lineRig) {
			r.mcp.manifestFor = func(*http.Request) *proxy.RouteManifest { return off }
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, c := range []struct {
				call lineCall
				ran  bool
			}{{lineCalls[1], true}, {lineCalls[0], false}} {
				r := newLineRig(t, hookedManifest("beforeChange"))
				l := r.mcp.line.rest
				empty := fill(t, l)
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- r.send(t, c.call) }()
				eventually(t, "the call is waiting", func() bool { return l.waitingNow() == 1 })
				change(r)
				empty()
				rec := <-done
				body := bodyOf(rec.Body.Bytes())
				message, _ := body["message"].(string)
				if rec.Code < 400 || (body["before_hook_ran"] == true) != c.ran || strings.Contains(message, "before hook") != c.ran || strings.HasPrefix(message, ".") {
					t.Errorf("%s: %d %v, want before_hook_ran %v", c.call.name, rec.Code, body, c.ran)
				}
			}
		})
	}
}
