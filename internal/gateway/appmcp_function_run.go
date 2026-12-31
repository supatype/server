package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/supatype/server/internal/bodybudget"
	"github.com/supatype/server/internal/studioauth"
	"golang.org/x/sync/semaphore"
)

// What a function reads and writes through the project's API while it serves an app MCP call takes a turn on
// PostgREST like the app MCP's own calls, in the line of the user the call is for. Otherwise a few dozen
// functions at once would take every connection the line leaves to the project's normal API.
//
// The request is known by the token it is made with: the one the gateway minted for that call, which names
// the tool (studioauth.MintAppMCPToolToken). Nobody else can make one, since it is signed with the project's
// secret and every other issuer drops or refuses the claim, and the user in it is the one the call was
// admitted for. So it can neither be forged nor put a request to another user's account. A function that calls
// the API with another key, the service role key it was granted for one, makes a request like any other of that
// key, and nothing in it says which call it is for: it does not wait.
//
// Nothing here can lock up. A function holds a turn in the lane of the functions while it waits in the lane
// of PostgREST, and what has a turn there waits for no lane: hooks run before the turn is taken and after it
// is given back, and a function that calls another function takes no second turn for it.

// functionRun is a request to the project's API by a function that serves an app MCP call.
type functionRun struct {
	app *appMCP
	sub string
	// body is the request's body as it arrives, nil when there is none.
	body   *arrivingBody
	hooked bool
	// free gives back the room the body takes, nil when it has none.
	free func()
}

// arrivingBody is a request body on its connection, which knows when all of it has been read.
type arrivingBody struct {
	io.ReadCloser
	arrived bool
}

func (b *arrivingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.arrived = b.arrived || errors.Is(err, io.EOF)
	return n, err
}

type functionRunKey struct{}

func functionRunOf(r *http.Request) *functionRun {
	f, _ := r.Context().Value(functionRunKey{}).(*functionRun)
	return f
}

// markFunctionRuns marks the requests functions make for an app MCP call, for dataInTurn further in.
func (a *appMCP) markFunctionRuns(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sub := a.functionRunFor(bearerToken(r)); sub != "" {
			run := &functionRun{app: a, sub: sub}
			defer run.giveBack()
			r = r.WithContext(context.WithValue(r.Context(), functionRunKey{}, run))
			if r.ContentLength != 0 && r.Body != nil {
				run.body = &arrivingBody{ReadCloser: r.Body}
				r.Body = run.body
			}
		}
		next.ServeHTTP(w, r)
	})
}

// expiredGrace is how long after its end a function's token is still known as one. PostgREST serves a token for
// 30 seconds after it, for clocks that differ.
const expiredGrace = time.Minute

// functionRunFor is the user a function's token was minted for, or nothing for any other token. One that
// expired longer ago than expiredGrace is any other token too: it goes to PostgREST at once, which refuses it
// before it takes a connection, as it does every expired token.
func (a *appMCP) functionRunFor(bearer string) string {
	if !namesTool(bearer) {
		return ""
	}
	claims := jwt.MapClaims{}
	err := a.verify.Try(func(secret string) error {
		claims = jwt.MapClaims{}
		_, err := jwt.NewParser(jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithoutClaimsValidation()).
			ParseWithClaims(bearer, claims, func(*jwt.Token) (any, error) { return []byte(secret), nil })
		return err
	})
	if exp, _ := claims.GetExpirationTime(); err != nil || exp == nil || a.now().Sub(exp.Time) > expiredGrace {
		return ""
	}
	sub, _ := claims["sub"].(string)
	return strings.TrimSpace(sub)
}

// namesTool reads the token without checking it, so that a token that names no tool costs no signature check.
func namesTool(bearer string) bool {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(bearer, claims); err != nil {
		return false
	}
	tool, _ := claims[studioauth.AppMCPToolClaim].(string)
	return tool != ""
}

// unread reports whether some of the body is still on its connection. A hook or the GraphQL checks may have
// read it.
func (f *functionRun) unread() bool { return f.body != nil && !f.body.arrived }

// holdBody makes room for a body that is about to be read whole, to show it to a hook or to check a query. It is
// in memory until the request ends, so it takes all it weighs for as long. It answers the refusal itself.
//
// What a before hook puts in its place is not weighed again: that hook has run, and a refusal now would have it
// run twice.
func (f *functionRun) holdBody(w http.ResponseWriter, r *http.Request) bool {
	n := r.ContentLength
	if n < 0 {
		n = maxAppBody
	}
	if !f.reserve(w, r, n) {
		return false
	}
	f.limitArrival(w)
	return true
}

// limitArrival gives the body so long to come: whoever sends one slowly must not keep a turn, or room, that
// others wait for. The HTTP server lifts the limit at the body's end.
func (f *functionRun) limitArrival(w http.ResponseWriter) {
	if f.unread() {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(f.app.line.rest.maxAnswer))
	}
}

// reserve takes room for n bytes, all there is for a body larger than that, or refuses the request.
func (f *functionRun) reserve(w http.ResponseWriter, r *http.Request, n int64) bool {
	room := f.app.functionBodies
	n = min(n, room.size)
	if !room.TryAcquire(n) {
		ref := &bodybudget.Refusal{Reason: bodybudget.NoRoom, Limit: room.size}
		bodybudget.Refuse(w, r, func(w http.ResponseWriter) { writeBodyRefusal(w, ref) })
		return false
	}
	f.free = sync.OnceFunc(func() { room.Release(n) })
	return true
}

func (f *functionRun) giveBack() {
	if f.free != nil {
		f.free()
	}
}

// inTurn runs the request once it has its turn on PostgREST. A body nobody has read waits on its connection,
// where it takes no more than the receive buffer (waitingPart), and leaves its room when it is sent on.
func (f *functionRun) inTurn(w http.ResponseWriter, r *http.Request, next http.Handler) {
	// The call it serves already holds its place and is still there, so the request waits for its turn for
	// as long as that call is, past the lane's longest wait.
	ask := turnAsk{
		lane: f.app.line.rest, visitor: visitor{sub: f.sub, ofFunction: true},
		hookRan: func() bool { return f.hooked }, unread: f.unread(),
	}
	if ask.unread && !f.waitUnread(w, r) {
		return
	}
	f.app.inTurn(w, r, ask, func(w http.ResponseWriter, r *http.Request) {
		if ask.unread {
			f.giveBack()
			f.limitArrival(w)
		}
		next.ServeHTTP(&upstreamAnswer{ResponseWriter: w}, r)
	})
}

// waitUnread makes room for a body to wait on its connection. It answers the refusal itself.
func (f *functionRun) waitUnread(w http.ResponseWriter, r *http.Request) bool {
	n := r.ContentLength
	if n < 0 || n > waitingPart {
		n = waitingPart
		bodybudget.HoldBack(r.Context())
	}
	return f.reserve(w, r, n)
}

// waitingRoom is how many bytes of bodies may wait.
type waitingRoom struct {
	*semaphore.Weighted
	size int64
}

func newWaitingRoom(size int64) waitingRoom {
	return waitingRoom{Weighted: semaphore.NewWeighted(size), size: size}
}
