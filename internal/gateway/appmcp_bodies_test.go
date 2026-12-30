package gateway

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/bodybudget"
	"github.com/supatype/server/internal/mcpproof"
)

// unread fails the test when the body of a refused call is read.
type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) {
	u.t.Error("the body of a refused call was read")
	return 0, io.EOF
}

// create sends a create of the given body, with its length stated or not.
func (r *lineRig) create(t *testing.T, token string, body io.Reader, length int64) *httptest.ResponseRecorder {
	t.Helper()
	return r.do(http.MethodPost, "/rest/v1/task?select=id", func(req *http.Request) {
		var sent []byte
		if held, ok := body.(*bytes.Reader); ok {
			sent, _ = io.ReadAll(held)
			_, _ = held.Seek(0, io.SeekStart)
		}
		patient(proven(token, testMCPKey, string(sent)))(req)
		req.Body, req.ContentLength = io.NopCloser(body), length
	})
}

// taskOf is a create whose body weighs n bytes.
func taskOf(n int) []byte {
	const around = `{"title":""}`
	return []byte(`{"title":"` + strings.Repeat("x", n-len(around)) + `"}`)
}

// assertNoBodies fails when the room of any call was not given back.
func (r *lineRig) assertNoBodies(t *testing.T) {
	t.Helper()
	b := r.mcp.bodies
	var shares []*bodybudget.Share
	for _, user := range []string{"x", "y"} {
		s, ref := b.Take("", user, b.Limits().PerUser/4)
		if ref != nil {
			t.Fatalf("room was not given back: %+v", ref)
		}
		shares = append(shares, s)
	}
	for _, s := range shares {
		s.Release()
	}
}

func TestACallThereIsNoRoomForIsRefused(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.mcp.bodies = newAppBodies(64<<20, true)
	share := r.mcp.bodies.Limits().PerUser
	tok := signApp(t, appClaims(withClaim("sub", "big")))
	own, _ := r.mcp.bodies.Take("", "big", share)
	rec := r.create(t, tok, strings.NewReader("{}"), 2)
	body := bodyOf(rec.Body.Bytes())
	if rec.Code != http.StatusTooManyRequests || body["reason"] != "user_bodies" || body["limit"] != float64(share) ||
		rec.Header().Get("Retry-After") != "1" || rec.Header().Get("X-Supatype-App-Line-Refused") == "" {
		t.Errorf("over the user's share: %d %v %v", rec.Code, rec.Header(), body)
	}
	own.Release()
	for _, user := range []string{"a", "b", "c"} {
		s, _ := r.mcp.bodies.Take("", user, 1<<20)
		defer s.Release()
	}
	rec = r.create(t, tok, strings.NewReader("{}"), -1)
	if body := bodyOf(rec.Body.Bytes()); rec.Code != http.StatusTooManyRequests || body["reason"] != "bodies" || rec.Header().Get("Retry-After") != "5" {
		t.Errorf("over the project's, of no stated length: %d %v", rec.Code, body)
	}
	if rec := r.create(t, tok, bytes.NewReader(taskOf(60<<10)), 60<<10); rec.Code >= 400 {
		t.Errorf("a small call beside large ones: %d %s", rec.Code, rec.Body)
	}
}

// A body that is small on the wire and large once it is taken apart is refused when that does not fit.
func TestADenseBodyThereIsNoRoomForIsRefused(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.mcp.bodies = newAppBodies(64<<20, true)
	for _, user := range []string{"a", "b"} {
		s, _ := r.mcp.bodies.Take("", user, 1<<20)
		defer s.Release()
	}
	dense := []byte("[" + strings.Repeat("{},", 30<<10) + "{}]")
	tok := signApp(t, appClaims())
	rec := r.create(t, tok, bytes.NewReader(dense), int64(len(dense)))
	if body := bodyOf(rec.Body.Bytes()); rec.Code != http.StatusTooManyRequests || body["reason"] != "bodies" {
		t.Errorf("answer %d %v", rec.Code, body)
	}
	if n := r.ran(); n != 0 {
		t.Errorf("%d things ran", n)
	}
	text := taskOf(len(dense))
	if rec := r.create(t, tok, bytes.NewReader(text), int64(len(text))); rec.Code >= 400 {
		t.Errorf("one text of the same length: %d %s", rec.Code, rec.Body)
	}
}

func TestTheRoomOfACallIsGivenBackHoweverItEnds(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.mcp.bodies = newAppBodies(64<<20, true)
	tok := signApp(t, appClaims())
	big := taskOf(maxAppBody)
	for range 5 {
		for _, length := range []int64{int64(len(big)), -1} {
			if rec := r.create(t, tok, bytes.NewReader(big), length); rec.Code >= 400 {
				t.Fatalf("length %d: %d %s", length, rec.Code, rec.Body)
			}
		}
		if rec := r.create(t, tok, bytes.NewReader([]byte(`{}`)), 100); rec.Code != http.StatusBadRequest {
			t.Errorf("a body cut short: %d %s", rec.Code, rec.Body)
		}
		if rec := r.create(t, tok, bytes.NewReader(taskOf(maxAppBody+1)), -1); rec.Code != http.StatusBadRequest {
			t.Errorf("too large and not stated: %d %s", rec.Code, rec.Body)
		}
		if rec := r.create(t, tok, unread{t}, maxAppBody+1); rec.Code != http.StatusBadRequest {
			t.Errorf("too large: %d %s", rec.Code, rec.Body)
		}
	}
	r.assertNoBodies(t)
}

// Only a caller with a token the project signed, still in force, may take any room. A token another service
// signed is not an app MCP call at all, and passes to the data API, which refuses it, as it always did.
func TestAStrangerTakesNoRoom(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.mcp.bodies = nil // taking from it would panic
	if rec := r.create(t, signApp(t, appClaims(withClaim("exp", 1))), unread{t}, 100); rec.Code != http.StatusUnauthorized {
		t.Errorf("expired: %d %s", rec.Code, rec.Body)
	}
	good := signApp(t, appClaims())
	forged := good[:strings.LastIndex(good, ".")+1] + strings.Repeat("A", 43)
	if rec := r.create(t, forged, bytes.NewReader(taskOf(100)), 100); rec.Code != http.StatusOK {
		t.Errorf("forged: %d %s", rec.Code, rec.Body)
	}
}

func TestAToolsArgumentsOverTheMostAreRefusedInItsOwnWords(t *testing.T) {
	r := newLineRig(t, lineManifest())
	rec := r.do(http.MethodPost, "/app-mcp/tools/summarise_week", func(req *http.Request) {
		proven(signApp(t, appClaims()), testMCPKey, "")(req)
		req.Body, req.ContentLength = io.NopCloser(unread{t}), maxAppBody+1
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "the arguments are over") {
		t.Errorf("answer %d %s", rec.Code, rec.Body)
	}
}

// The key exchange has no bearer to count against, so it may only be small.
func TestAKeyExchangeIsNotReadPastItsMost(t *testing.T) {
	r := newLineRig(t, lineManifest())
	body := &counted{r: bytes.NewReader(make([]byte, 1<<20))}
	rec := r.do(http.MethodPost, "/app-mcp/auth/key", func(req *http.Request) {
		req.Header.Set(mcpproof.Header, mcpproof.Sign(testMCPKey, mcpproof.Call{Method: req.Method, Target: req.URL.RequestURI()}, time.Now()))
		req.Body, req.ContentLength = io.NopCloser(body), -1
	})
	if rec.Code < 400 || body.n > 64<<10 {
		t.Errorf("answer %d after %d bytes were read", rec.Code, body.n)
	}
}

type counted struct {
	r io.Reader
	n int
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func TestTheBodyBudgetFollowsTheContainer(t *testing.T) {
	for name, c := range map[string]struct {
		limit   int64
		limited bool
		size    int64
	}{
		"64 MiB":            {64 << 20, true, 4 << 20},
		"too small for any": {16 << 20, true, 2 * maxAppBody},
		"no limit":          {0, false, maxBodyBudget},
	} {
		if l := newAppBodies(c.limit, c.limited).Limits(); l.Size != c.size || l.PerUser != c.size/2 {
			t.Errorf("%s: %+v, want %d in all and half for a user", name, l, c.size)
		}
	}
}
