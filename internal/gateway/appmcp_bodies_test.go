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

// small gives the rig the body budget of a container of 64 MiB: 4 MiB, 3 of them for large bodies.
func (r *lineRig) small() *bodybudget.Budget {
	r.mcp.bodies = newAppBodies(64<<20, true)
	return r.mcp.bodies
}

// takeRoom takes 1 MiB for each user, and returns what gives it back.
func takeRoom(t *testing.T, b *bodybudget.Budget, users ...string) (free func()) {
	t.Helper()
	var shares []*bodybudget.Share
	for _, user := range users {
		s, ref := b.Take(t.Context(), bodybudget.Ask{User: user, Length: 1 << 20})
		if ref != nil {
			t.Fatalf("no room for %s: %+v", user, ref)
		}
		shares = append(shares, s)
	}
	return func() {
		for _, s := range shares {
			s.Release()
		}
	}
}

// createIn is create, by a caller that waits so many seconds at most.
func (r *lineRig) createIn(t *testing.T, seconds, token string, body []byte) (*httptest.ResponseRecorder, time.Duration) {
	t.Helper()
	start := time.Now()
	rec := r.do(http.MethodPost, "/rest/v1/task?select=id", func(req *http.Request) {
		proven(token, testMCPKey, string(body))(req)
		req.Header.Set("X-Supatype-App-Line-Wait", seconds)
	})
	return rec, time.Since(start)
}

func TestABodyWaitsForRoomAndIsThenServed(t *testing.T) {
	r := newLineRig(t, lineManifest())
	free := takeRoom(t, r.small(), "a", "b", "c")
	time.AfterFunc(300*time.Millisecond, free)
	rec, took := r.createIn(t, "5", signApp(t, appClaims()), taskOf(1<<20))
	if rec.Code >= 400 || took < 250*time.Millisecond {
		t.Errorf("%d after %v: %.200s", rec.Code, took, rec.Body)
	}
	takeRoom(t, r.mcp.bodies, "x", "y", "z")
}

// The wait for room and the wait for a turn come out of the same time.
func TestABodyAndItsCallWaitForOneTimeAndNotTwo(t *testing.T) {
	r := newLineRig(t, lineManifest())
	free := takeRoom(t, r.small(), "a", "b", "c")
	time.AfterFunc(1200*time.Millisecond, free)
	defer fill(t, r.mcp.line.rest)()
	rec, took := r.createIn(t, "2", signApp(t, appClaims()), taskOf(1<<20))
	if body := bodyOf(rec.Body.Bytes()); body["reason"] != "wait_expired" || took < 1900*time.Millisecond || took > 2700*time.Millisecond {
		t.Errorf("%v after %v, want a refusal by the line after 2s in all", body, took)
	}
}

func TestACallThereIsNoRoomForIsRefused(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.small()
	tok := signApp(t, appClaims(withClaim("sub", "big")))
	free := takeRoom(t, r.mcp.bodies, "big", "big")
	rec, took := r.createIn(t, "1", tok, taskOf(1<<20))
	body := bodyOf(rec.Body.Bytes())
	if rec.Code != http.StatusTooManyRequests || body["reason"] != "user_bodies" || body["limit"] != float64(2<<20) ||
		rec.Header().Get("Retry-After") != "1" || rec.Header().Get("X-Supatype-App-Line-Refused") == "" || took < 900*time.Millisecond {
		t.Errorf("over the user's share: %d %v %v after %v", rec.Code, rec.Header(), body, took)
	}
	free()
	takeRoom(t, r.mcp.bodies, "a", "b", "c")
	rec, _ = r.createIn(t, "1", tok, taskOf(1<<20))
	if body := bodyOf(rec.Body.Bytes()); rec.Code != http.StatusTooManyRequests || body["reason"] != "bodies" || rec.Header().Get("Retry-After") != "5" {
		t.Errorf("over the project's: %d %v", rec.Code, body)
	}
	if rec, took := r.createIn(t, "5", tok, taskOf(60<<10)); rec.Code >= 400 || took > time.Second {
		t.Errorf("a small call beside large ones: %d after %v %s", rec.Code, took, rec.Body)
	}
}

// A body that is small on the wire and large once it is taken apart waits for room for that.
func TestADenseBodyWaitsForRoomForItsValues(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.small()
	dense := []byte("[" + strings.Repeat("{},", 30<<10) + "{}]")
	other, ref := r.mcp.bodies.Take(t.Context(), bodybudget.Ask{User: "a", Length: int64(len(dense))})
	if ref == nil {
		ref = other.Weigh(t.Context(), dense)
	}
	if ref != nil {
		t.Fatal(ref)
	}
	tok := signApp(t, appClaims())
	rec, _ := r.createIn(t, "1", tok, dense)
	if body := bodyOf(rec.Body.Bytes()); rec.Code != http.StatusTooManyRequests || body["reason"] != "bodies" {
		t.Errorf("answer %d %v", rec.Code, body)
	}
	if n := r.ran(); n != 0 {
		t.Errorf("%d things ran", n)
	}
	if rec, _ := r.createIn(t, "1", tok, taskOf(len(dense))); rec.Code >= 400 {
		t.Errorf("one text of the same length: %d %s", rec.Code, rec.Body)
	}
	other.Release()
	if rec, _ := r.createIn(t, "1", tok, dense); rec.Code == http.StatusTooManyRequests {
		t.Errorf("with room again: %d %s", rec.Code, rec.Body)
	}
}

func TestWhatACallIsToldWhenItsBodyIsNotTakenIn(t *testing.T) {
	for reason, want := range map[bodybudget.Reason]struct {
		status int
		text   string
	}{
		bodybudget.LineFull:  {http.StatusTooManyRequests, "32 calls with as much data"},
		bodybudget.Abandoned: {statusClientClosed, "abandoned"},
	} {
		rec := httptest.NewRecorder()
		writeBodyRefusal(rec, &bodybudget.Refusal{Reason: reason, Limit: 32}, false)
		if rec.Code != want.status || !strings.Contains(rec.Body.String(), want.text) {
			t.Errorf("reason %d: %d %s", reason, rec.Code, rec.Body)
		}
	}
}

func TestTheRoomOfACallIsGivenBackHoweverItEnds(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.small()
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
		if rec := r.create(t, tok, strings.NewReader(""), maxAppBody+1); rec.Code != http.StatusBadRequest {
			t.Errorf("too large: %d %s", rec.Code, rec.Body)
		}
	}
	takeRoom(t, r.mcp.bodies, "x", "y", "z")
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
		req.Body, req.ContentLength = io.NopCloser(strings.NewReader("")), maxAppBody+1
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
