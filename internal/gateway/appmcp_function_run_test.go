package gateway

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/studioauth"
)

// What a function asks of the project's API while it serves an app MCP call waits its turn on PostgREST too.

// functionToken is what the gateway gives a function to call the API with for sub.
func functionToken(t *testing.T, sub string, minted time.Time) string {
	t.Helper()
	token, err := studioauth.MintAppMCPToolToken(testJWTSecret, "authenticated", appClaims(withClaim("sub", sub)), "summarise_week", nil, minted)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// waitingOfFunctions is how many requests of functions wait in the lane.
func (l *lane) waitingOfFunctions() (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, u := range l.users {
		n += len(u.waiting) - len(u.placesWaiting())
	}
	return n
}

// runsFunctions makes the functions worker run code, given the function's name and the token it is called with.
func (s *lineStack) runsFunctions(run func(name, token string) error) {
	s.functions.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if err := run(name, bearerToken(r)); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
}

// request is one request a function makes of the API with token, and an error unless it is answered 200.
func (s *lineStack) request(method, path, token, body string) error {
	req, err := http.NewRequest(method, s.gateway.URL+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if got, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, got)
	}
	return nil
}

// atOnce runs n of do at once and returns the first error.
func atOnce(n int, do func() error) error {
	errs := make(chan error, n)
	for range n {
		go func() { errs <- do() }()
	}
	var first error
	for range n {
		if err := <-errs; first == nil {
			first = err
		}
	}
	return first
}

func TestE2EAFunctionsOwnRequestsTakeTurnsOnPostgREST(t *testing.T) {
	for name, one := range map[string][3]string{
		"reads":   {http.MethodGet, "/rest/v1/task", ""},
		"writes":  {http.MethodPost, "/rest/v1/task", `{"title":"x"}`},
		"GraphQL": {http.MethodPost, "/graphql/v1", `{"query":"{ a }"}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLineStack(t, 1, 10*time.Millisecond, func(c *config.Config) { c.GraphQLURL = c.PostgRESTURL })
			s.runsFunctions(func(_, token string) error {
				return atOnce(3, func() error { return s.request(one[0], one[1], token, one[2]) })
			})
			var waits []func() []string
			for _, sub := range []string{"user-a", "user-b", "user-c"} {
				waits = append(waits, burst(s.client(t, 0, sub), "summarise_week", 10))
			}
			for _, wait := range waits {
				if bad := wait(); len(bad) > 0 {
					t.Errorf("%d function calls failed, first: %s", len(bad), bad[0])
				}
			}
			if peak := s.rest.highest(); peak > 8 {
				t.Errorf("%d requests on PostgREST at once, want at most 8", peak)
			}
			assertEmpty(t, s.mcp.line.rest)
		})
	}
}

// One place in each lane: were a function's request to need a place its own call holds, none of this would end.
func TestE2EAFunctionThatCallsAnotherAndTheAPIDoesNotLockUp(t *testing.T) {
	m := hookedManifest("beforeChange")
	s := newLineStackOf(t, m, 1, 0, func(c *config.Config) { c.AppMCPRestCalls, c.AppMCPFunctionCalls = 1, 1 })
	s.runsFunctions(func(name, token string) error {
		switch name {
		case "on-task": // the hook, which reads with the project's own key
			return s.request(http.MethodGet, "/rest/v1/task", "service-role-key", "")
		case "inner":
			return s.request(http.MethodPost, "/rest/v1/task", token, `{"title":"x"}`)
		}
		if err := s.request(http.MethodPost, "/functions/v1/inner", token, `{}`); err != nil {
			return err
		}
		return atOnce(3, func() error { return s.request(http.MethodGet, "/rest/v1/task", token, "") })
	})
	start := time.Now()
	if bad := burst(s.client(t, 0, "user-a"), "summarise_week", 4)(); len(bad) > 0 {
		t.Errorf("%d calls failed, first: %s", len(bad), bad[0])
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("it took %v", took)
	}
	if n := s.rest.count("user-a"); n != 4*4 {
		t.Errorf("%d requests of the functions reached PostgREST, want 16", n)
	}
	assertEmpty(t, s.mcp.line.rest)
	assertEmpty(t, s.mcp.line.functions)
}

// A function that reads forty records at once worked before there was a line.
func TestE2EAFunctionThatAsksForMoreThanAUserMayHaveWaitingIsServed(t *testing.T) {
	s := newLineStack(t, 1, 5*time.Millisecond)
	s.runsFunctions(func(_, token string) error {
		return atOnce(140, func() error { return s.request(http.MethodGet, "/rest/v1/task", token, "") })
	})
	if msg := callOnce(context.Background(), s.client(t, 0, "user-a"), "summarise_week"); msg != "" {
		t.Error(msg)
	}
}

// signedWith is a user's token with claims of its own, signed with secret.
func signedWith(t *testing.T, secret string, extra jwt.MapClaims) string {
	t.Helper()
	claims := jwt.MapClaims{"sub": "user-1", "role": "authenticated", "aud": "authenticated", "exp": time.Now().Add(time.Hour).Unix()}
	maps.Copy(claims, extra)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// assertWaits reads with token while the lane is full, and checks whether the read waits for a turn.
func assertWaits(t *testing.T, token string, waits bool) {
	t.Helper()
	r := newLineRig(t, lineManifest())
	l := r.mcp.line.rest
	empty := fill(t, l)
	done := make(chan int, 1)
	go func() {
		done <- r.do(http.MethodGet, "/rest/v1/task", func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+token)
		}).Code
	}()
	if waits {
		eventually(t, "it waits", func() bool { return l.waitingOfFunctions() == 1 })
		if n := r.ran(); n != 0 {
			t.Errorf("%d things ran before it had its turn", n)
		}
		empty()
		<-done
	} else {
		eventually(t, "it is served beside a full lane", func() bool { return len(done) == 1 })
		empty()
	}
	assertEmpty(t, l)
}

// The mark is the gateway's own signature: nothing else puts a request in the line, or keeps it out.
func TestOnlyATokenTheGatewayMadeForAFunctionPutsARequestInTheLine(t *testing.T) {
	tool := jwt.MapClaims{studioauth.AppMCPToolClaim: "summarise_week"}
	for name, c := range map[string]struct {
		token string
		waits bool
	}{
		"a function's token":                   {functionToken(t, "user-1", time.Now()), true},
		"one that has just expired":            {functionToken(t, "user-1", time.Now().Add(-70*time.Second)), true},
		"one that expired long ago":            {functionToken(t, "user-1", time.Now().Add(-125*time.Second)), false},
		"a user's own token":                   {signedWith(t, testJWTSecret, nil), false},
		"a user's token that claims to be one": {signedWith(t, "another-secret-of-somebody-else-entirely", tool), false},
		"the service role key":                 {"service-role-key", false},
		"a function's token that names nobody": {signedWith(t, testJWTSecret, jwt.MapClaims{studioauth.AppMCPToolClaim: "x", "sub": " "}), false},
		"a user's token with an empty tool":    {signedWith(t, testJWTSecret, jwt.MapClaims{studioauth.AppMCPToolClaim: ""}), false},
		"no token":                             {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			assertWaits(t, c.token, c.waits)
		})
	}
}

// The turn is counted for the user the call is for, so a user's functions cannot take more than their share.
func TestAFunctionsRequestsAreCountedForTheUserOfItsCall(t *testing.T) {
	s := newLineStack(t, 1, 0)
	s.rest.held["user-a"] = true
	token := functionToken(t, "user-a", time.Now())
	done := make(chan error, 1)
	go func() {
		done <- atOnce(12, func() error { return s.request(http.MethodGet, "/rest/v1/task", token, "") })
	}()
	eventually(t, "user-a runs what one user may", func() bool { return s.rest.count("user-a") == 7 })
	eventually(t, "the rest wait", func() bool { return s.mcp.line.rest.waitingOfFunctions() == 5 })
	start := time.Now()
	if msg := callOnce(context.Background(), s.client(t, 0, "user-b"), "task_list"); msg != "" || time.Since(start) > time.Second {
		t.Errorf("user-b: %q after %v", msg, time.Since(start))
	}
	s.rest.release()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// readUntilHungUp makes n reads as a function of user-a. hangUp ends them all from the function's side.
func (s *lineStack) readUntilHungUp(t *testing.T, n int) (hangUp func()) {
	t.Helper()
	token := functionToken(t, "user-a", time.Now())
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.gateway.URL+"/rest/v1/task", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		})
	}
	return func() { cancel(); wg.Wait() }
}

func TestAFunctionThatHangsUpKeepsItsTurnUntilPostgRESTIsDone(t *testing.T) {
	s := newLineStack(t, 1, 0)
	s.rest.held["user-a"] = true
	hangUp := s.readUntilHungUp(t, 9)
	l := s.mcp.line.rest
	eventually(t, "seven run and two wait", func() bool { return s.rest.count("user-a") == 7 && l.waitingOfFunctions() == 2 })
	hangUp()
	eventually(t, "those that waited have left", func() bool { return l.waitingOfFunctions() == 0 })
	time.Sleep(50 * time.Millisecond)
	if running, _, _, _ := l.counts(); running != 7 {
		t.Errorf("the lane counts %d running while PostgREST works on 7", running)
	}
	s.rest.release()
	eventually(t, "the turns are given back", func() bool { running, _, _, _ := l.counts(); return running == 0 })
	if n := s.rest.count("user-a"); n != 7 {
		t.Errorf("%d reached PostgREST, want 7", n)
	}
	assertEmpty(t, l)
}

// sendRaw writes a request with a stated length and as much of its body as given, on a connection of its own.
func (s *lineStack) sendRaw(t *testing.T, token string, length int, sent []byte) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(s.gateway.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_, _ = fmt.Fprintf(conn, "POST /rest/v1/task HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", token, length)
	go func() { _, _ = conn.Write(sent) }()
	return conn
}

func assertRoomIsFree(t *testing.T, room waitingRoom) {
	t.Helper()
	eventually(t, "the room for bodies is free", func() bool { return room.TryAcquire(room.size) })
	room.Release(room.size)
}

// Bodies that wait are memory of this container, so there are only so many, and the answer to one too many is
// whole although its body was never read.
func TestOnlySoManyLargeBodiesOfFunctionsWait(t *testing.T) {
	s := newLineStack(t, 1, 0)
	s.mcp.functionBodies = newWaitingRoom(3*waitingPart + 1<<10)
	l := s.mcp.line.rest
	empty := fill(t, l)
	token, body := functionToken(t, "user-a", time.Now()), string(taskOf(1<<20))
	done := make(chan error, 1)
	go func() {
		done <- atOnce(3, func() error { return s.request(http.MethodPost, "/rest/v1/task", token, body) })
	}()
	eventually(t, "three wait", func() bool { return l.waitingOfFunctions() == 3 })
	err := s.request(http.MethodPost, "/rest/v1/task", token, body)
	if err == nil || !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), `"reason":"bodies"`) || !strings.HasSuffix(strings.TrimSpace(err.Error()), "}") {
		t.Errorf("the fourth: %v, want a whole 429 bodies", err)
	}
	small := make(chan error, 1)
	go func() { small <- s.request(http.MethodPost, "/rest/v1/task", token, `{"title":"x"}`) }()
	eventually(t, "a small one still waits", func() bool { return l.waitingOfFunctions() == 4 })
	empty()
	for _, sent := range []chan error{done, small} {
		if err := <-sent; err != nil {
			t.Error(err)
		}
	}
	assertRoomIsFree(t, s.mcp.functionBodies)
	assertEmpty(t, l)
}

// A function's write waits for its turn past maxWait whichever hooks its table has, then runs once.
func TestAFunctionsWriteWaitsForItsTurnWhicheverHookItHas(t *testing.T) {
	for name, m := range map[string]*proxy.RouteManifest{
		"no hook": lineManifest(), "a before hook": hookedManifest("beforeChange"), "an after hook": hookedManifest("afterChange"),
	} {
		s := newLineStackOf(t, m, 1, 0)
		s.runsFunctions(func(string, string) error { return nil })
		l := s.mcp.line.rest
		l.maxWait = 20 * time.Millisecond
		empty := fill(t, l)
		defer empty()
		done := make(chan error, 1)
		go func() {
			done <- s.request(http.MethodPost, "/rest/v1/task", functionToken(t, "user-a", time.Now()), string(taskOf(900<<10)))
		}()
		eventually(t, name+": the write waits", func() bool { return l.waitingOfFunctions() == 1 })
		time.Sleep(3 * l.maxWait)
		select {
		case err := <-done:
			t.Fatalf("%s: answered %v while its call is alive and the lane is full, want it to wait", name, err)
		default:
		}
		empty()
		if err := <-done; err != nil {
			t.Errorf("%s: %v", name, err)
		}
		assertRoomIsFree(t, s.mcp.functionBodies)
		assertEmpty(t, l)
	}
}

func TestABodyOfUnknownLengthCountsForTheMostItMayWeigh(t *testing.T) {
	r := newLineRig(t, lineManifest())
	r.mcp.functionBodies = newWaitingRoom(2 * maxAppBody)
	req := httptest.NewRequest(http.MethodPost, "/rest/v1/task", nil)
	req.ContentLength = -1
	f := &functionRun{app: r.mcp}
	if !f.holdBody(httptest.NewRecorder(), req) || r.mcp.functionBodies.TryAcquire(maxAppBody+1) {
		t.Error("it did not take the room of the largest body")
	}
	f.giveBack()
	assertRoomIsFree(t, r.mcp.functionBodies)
}

// A body that never comes would otherwise hold a turn for as long as its connection stands.
func TestAFunctionThatStopsSendingLosesItsTurn(t *testing.T) {
	s := newLineStack(t, 1, 0)
	l := s.mcp.line.rest
	l.maxAnswer = 300 * time.Millisecond
	s.sendRaw(t, functionToken(t, "user-a", time.Now()), 1<<20, []byte(`{"title":`))
	running := func() int { n, _, _, _ := l.counts(); return n }
	eventually(t, "it has its turn", func() bool { return running() == 1 })
	eventually(t, "the turn is given back", func() bool { return running() == 0 })
	assertEmpty(t, l)
}

// Nor may it hold the room that others need for a body to show a hook.
func TestAFunctionThatStopsSendingToAHookGivesTheRoomBack(t *testing.T) {
	s := newLineStackOf(t, hookedManifest("beforeChange"), 1, 0)
	s.mcp.line.rest.maxAnswer = 300 * time.Millisecond
	room := s.mcp.functionBodies
	s.sendRaw(t, functionToken(t, "user-a", time.Now()), 1<<20, []byte(`{"title":`))
	eventually(t, "it has its room", func() bool {
		free := room.TryAcquire(room.size)
		if free {
			room.Release(room.size)
		}
		return !free
	})
	assertRoomIsFree(t, room)
}

func TestAPanicUnderAFunctionsRequestGivesEverythingBack(t *testing.T) {
	r := newLineRig(t, lineManifest())
	h := r.mcp.markFunctionRuns(dataInTurn(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })))
	req := httptest.NewRequest(http.MethodPost, "/rest/v1/task", bytes.NewReader(taskOf(100<<10)))
	req.Header.Set("Authorization", "Bearer "+functionToken(t, "user-a", time.Now()))
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	assertRoomIsFree(t, r.mcp.functionBodies)
	assertEmpty(t, r.mcp.line.rest)
}

func mustJoin(t *testing.T, l *lane, visitors ...visitor) (joined []*laneWaiter) {
	t.Helper()
	for _, v := range visitors {
		w, _, ref := l.join(v, projectCaps{})
		if ref != nil {
			t.Fatalf("%+v was refused: %+v", v, ref)
		}
		joined = append(joined, w)
	}
	return joined
}

// What functions ask for takes no place from the agents' own calls, and is not pushed out by them.
func TestRequestsOfFunctionsTakeNoPlaceInTheLine(t *testing.T) {
	l := testLane(1, func(c *laneConfig) { c.maxWaiting, c.perUser, c.waitingPerUser = 3, 1, 1 })
	held := mustEnter(t, l, "x")
	inner := mustJoin(t, l, slices.Repeat([]visitor{{sub: "a", ofFunction: true}}, 50)...)
	direct := mustJoin(t, l, visitor{sub: "a"}, visitor{sub: "a"}, visitor{sub: "b"})
	if _, _, ref := l.join(visitor{sub: "a"}, projectCaps{}); ref == nil || ref.reason != laneUserFull || ref.limit != 2 {
		t.Errorf("a third call of a's own = %+v, want user_full at 2", ref)
	}
	if _, _, ref := l.join(visitor{sub: "c"}, projectCaps{}); ref != nil {
		t.Errorf("a new user found no place: %+v", ref)
	}
	if direct[1].state != pushedOut {
		t.Error("the newest of a's own calls should have made room")
	}
	for _, w := range inner {
		if w.state != inLine {
			t.Fatal("a function's request was pushed out")
		}
	}
	held.leave()
}

// A user who is never idle is never forgotten by the lane, so a place not given back, or given back by a
// request that took none, would add up.
func TestAUserWhoIsNeverIdleGetsTheirPlacesBack(t *testing.T) {
	l := testLane(9, func(c *laneConfig) { c.perUser, c.waitingPerUser = 2, 1 })
	for _, ofFunction := range []bool{false, true} {
		v := visitor{sub: "a", ofFunction: ofFunction}
		held, _ := l.enter(t.Context(), v, projectCaps{}, time.Second)
		for i := range 20 {
			next, ref := l.enter(t.Context(), v, projectCaps{}, time.Second)
			if ref != nil {
				t.Fatalf("call %d (of a function: %v) was refused: %+v", i, ofFunction, ref)
			}
			held.leave()
			held = next
		}
		want := 1
		if ofFunction {
			want = 0
		}
		if got := l.users["a"].places; got != want {
			t.Errorf("of a function: %v: %d places are taken, want %d", ofFunction, got, want)
		}
		held.leave()
	}
	assertEmpty(t, l)
}

// Calls and functions' requests that finish, give up, go away and are pushed out at random leave no count
// behind.
func TestALaneKeepsItsCountWithFunctionsInIt(t *testing.T) {
	l := testLane(5, func(c *laneConfig) {
		c.perUser, c.waitingPerUser, c.maxWaiting, c.maxWait = 3, 4, 9, 4*time.Millisecond
	})
	var refused [2]atomic.Int64 // those of functions, and the others
	var wg sync.WaitGroup
	for i := range 3000 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond+upTo(9000)*time.Microsecond)
			defer cancel()
			v := visitor{sub: fmt.Sprintf("u%d", i%11), ofFunction: i%2 == 0}
			turn, ref := l.enter(ctx, v, projectCaps{}, time.Minute)
			if ref != nil {
				if ref.reason == laneFull || ref.reason == laneUserFull {
					refused[i%2].Add(1)
				}
				return
			}
			defer turn.leave()
			if running, waiting, _, _ := l.counts(); running > 5 || waiting < 0 || waiting > 9 {
				t.Errorf("%d running and %d waiting, want at most 5 and 0 to 9", running, waiting)
			}
			time.Sleep(upTo(100) * time.Microsecond)
		})
	}
	wg.Wait()
	if refused[0].Load() != 0 || refused[1].Load() == 0 {
		t.Errorf("a full line refused %d requests of functions and %d calls, want none and some", refused[0].Load(), refused[1].Load())
	}
	assertEmpty(t, l)
}

// A request a function makes waits for its turn for as long as the call it serves is alive, past maxWait.
func TestAFunctionRequestWaitsForItsTurnWhileTheCallIsAlive(t *testing.T) {
	r := newLineRig(t, lineManifest())
	l := r.mcp.line.rest
	l.maxWait = 30 * time.Millisecond
	empty := fill(t, l)
	defer empty()
	token := functionToken(t, "user-1", time.Now())
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- r.do(http.MethodGet, "/rest/v1/task", func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+token)
		})
	}()
	eventually(t, "the function's request waits", func() bool { return l.waitingOfFunctions() == 1 })
	time.Sleep(3 * l.maxWait)
	select {
	case rec := <-done:
		t.Fatalf("answered %d %s while its call is alive and the lane is full, want it to wait", rec.Code, rec.Body)
	default:
	}
	empty()
	rec := <-done
	if rec.Code != http.StatusOK {
		t.Errorf("answered %d %s after its turn came, want 200", rec.Code, rec.Body)
	}
	assertEmpty(t, l)
}

// A request a function makes whose call goes away is abandoned, even past maxWait, never refused as expired.
func TestAFunctionRequestWhoseCallGoesIsAbandonedNotExpired(t *testing.T) {
	r := newLineRig(t, lineManifest())
	l := r.mcp.line.rest
	l.maxWait = 30 * time.Millisecond
	empty := fill(t, l)
	defer empty()
	token := functionToken(t, "user-1", time.Now())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- r.do(http.MethodGet, "/rest/v1/task", func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+token)
			*req = *req.WithContext(ctx)
		})
	}()
	eventually(t, "the function's request waits", func() bool { return l.waitingOfFunctions() == 1 })
	time.Sleep(3 * l.maxWait)
	select {
	case rec := <-done:
		t.Fatalf("answered %d %s while its call is alive and the lane is full, want it to wait", rec.Code, rec.Body)
	default:
	}
	cancel()
	rec := <-done
	body := bodyOf(rec.Body.Bytes())
	if rec.Code != statusClientClosed || body["error"] != laneAbandoned || body["reason"] != nil {
		t.Errorf("answered %d %v, want 499 abandoned", rec.Code, body)
	}
	empty()
	assertEmpty(t, l)
}

// A function's write whose body is still on its connection and whose call goes away is answered whole as
// abandoned, and its body is dropped after the answer.
func TestAFunctionWriteWhoseCallGoesIsAnsweredWholeAbandoned(t *testing.T) {
	r := newLineRig(t, lineManifest())
	l := r.mcp.line.rest
	empty := fill(t, l)
	defer empty()
	token := functionToken(t, "user-1", time.Now())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/rest/v1/task", strings.NewReader(`{"title":"x"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		r.handler.ServeHTTP(rec, req)
		close(done)
	}()
	eventually(t, "the function's write waits", func() bool { return l.waitingOfFunctions() == 1 })
	cancel()
	<-done
	body := bodyOf(rec.Body.Bytes())
	if rec.Code != statusClientClosed || body["error"] != laneAbandoned || body["reason"] != nil {
		t.Errorf("answered %d %v, want 499 abandoned", rec.Code, body)
	}
	if got, want := rec.Header().Get("Content-Length"), fmt.Sprint(rec.Body.Len()); got != want || got == "" {
		t.Errorf("Content-Length = %q, want %s for a whole answer", got, want)
	}
	empty()
	assertRoomIsFree(t, r.mcp.functionBodies)
	assertEmpty(t, l)
}

// A body that was read, to show it to a hook or to check a query, is on the heap for as long as it waits, so
// it counts for all it weighs, and it does before the hook runs.
func TestE2EABodyThatIsReadCountsForAllItWeighs(t *testing.T) {
	const big = 1000 << 10
	for name, c := range map[string]struct{ path, body string }{
		"shown to a hook": {"/rest/v1/task", string(taskOf(big))},
		"a GraphQL query": {"/graphql/v1", `{"query":"{ a }","variables":{"v":"` + strings.Repeat("x", big) + `"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLineStackOf(t, hookedManifest("beforeChange"), 1, 0, func(c *config.Config) { c.GraphQLURL = c.PostgRESTURL })
			var hooks atomic.Int64
			s.runsFunctions(func(string, string) error { hooks.Add(1); return nil })
			s.mcp.functionBodies = newWaitingRoom(5 << 19)
			l, done := s.mcp.line.rest, make(chan error, 1)
			empty, token := fill(t, l), functionToken(t, "user-a", time.Now())
			go func() { done <- atOnce(2, func() error { return s.request(http.MethodPost, c.path, token, c.body) }) }()
			eventually(t, "two wait", func() bool { return l.waitingOfFunctions() == 2 })
			ran := hooks.Load()
			err := s.request(http.MethodPost, c.path, token, c.body)
			if err == nil || !strings.Contains(err.Error(), `"reason":"bodies"`) || hooks.Load() != ran {
				t.Errorf("the third: %v after %d more hooks, want it refused for its body before any", err, hooks.Load()-ran)
			}
			empty()
			if err := <-done; err != nil {
				t.Error(err)
			}
			assertRoomIsFree(t, s.mcp.functionBodies)
			assertEmpty(t, l)
		})
	}
}

// per_user_in_flight is how many calls an agent may have. What one of them reads in parallel is its own.
func TestE2EAProjectsCapsAreForCallsNotForWhatAFunctionAsks(t *testing.T) {
	m := toolManifest()
	m.MCPApp.Limits = &proxy.AppMCPLimits{PerUserInFlight: 2, PerProjectInFlight: 2}
	s := newLineStackOf(t, m, 1, 0)
	s.rest.held["user-a"] = true
	token := functionToken(t, "user-a", time.Now())
	done := make(chan error, 1)
	go func() {
		done <- atOnce(20, func() error { return s.request(http.MethodGet, "/rest/v1/task", token, "") })
	}()
	eventually(t, "the function reads as much as one user may", func() bool { return s.rest.count("user-a") == 7 })
	s.rest.release()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// The caps of a project hold for its calls whatever its functions ask for meanwhile, and in either order.
func TestTheCapsOfCallsAndOfFunctionsDoNotMix(t *testing.T) {
	l, caps := testLane(8), projectCaps{perUser: 2, perProject: 3}
	join := func(sub string, ofFunction bool, n int) (running int) {
		for range n {
			ask := caps
			if ofFunction {
				ask = projectCaps{}
			}
			w, _, ref := l.join(visitor{sub: sub, ofFunction: ofFunction}, ask)
			if ref != nil {
				t.Fatalf("%s: %+v", sub, ref)
			}
			if w.state == hasTurn {
				running++
			}
		}
		return running
	}
	if a, f, b, c := join("a", false, 3), join("a", true, 3), join("b", false, 2), join("c", true, 3); a != 2 || f != 3 || b != 1 || c != 2 {
		t.Errorf("%d and %d calls and %d and %d requests of functions run, want 2 and 1, 3 and 2", a, b, f, c)
	}
}
