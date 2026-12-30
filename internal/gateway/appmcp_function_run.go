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
	"github.com/supatype/server/internal/proxy"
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
			r = r.WithContext(context.WithValue(r.Context(), functionRunKey{}, run))
			if r.ContentLength != 0 && r.Body != nil {
				run.body = &arrivingBody{ReadCloser: r.Body}
				r.Body = run.body
			}
		}
		next.ServeHTTP(w, r)
	})
}

// functionRunFor is the user a function's token was minted for, or nothing for any other token. An expired one
// counts: PostgREST allows for clocks that differ, and would still serve it.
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
	if err != nil {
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

// inTurn runs the request once it has its turn on PostgREST. A body waits unread, in the receive buffer of its
// connection, or in memory when a hook was shown it, so there is only so much room for those that wait.
func (f *functionRun) inTurn(w http.ResponseWriter, r *http.Request, next http.Handler) {
	free, ok := f.roomForBody(r)
	if !ok {
		ref := &bodybudget.Refusal{Reason: bodybudget.NoRoom, Limit: f.app.functionBodies.size}
		bodybudget.Refuse(w, r, func(w http.ResponseWriter) { writeBodyRefusal(w, ref, f.hooked) })
		return
	}
	defer free()
	ask := turnAsk{
		lane: f.app.line.rest, visitor: visitor{sub: f.sub, ofFunction: true}, wait: proxy.AppMCPLineWait,
		hookRan: func() bool { return f.hooked }, unread: f.unread(),
	}
	f.app.inTurn(w, r, ask, func(w http.ResponseWriter, r *http.Request) {
		free()
		if ask.unread {
			// Whoever sends a body slowly must not keep a turn others wait for. The HTTP server lifts the limit
			// at the body's end.
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(ask.lane.maxAnswer))
		}
		next.ServeHTTP(&upstreamAnswer{ResponseWriter: w}, r)
	})
}

// roomForBody makes room for r's body to wait in, and returns what gives it back, once however often it is
// called. An unread body takes no more than the receive buffer of its connection.
func (f *functionRun) roomForBody(r *http.Request) (free func(), ok bool) {
	if r.ContentLength == 0 {
		return func() {}, true
	}
	n := int64(waitingPart)
	if r.ContentLength > 0 {
		n = min(n, r.ContentLength)
	}
	room := f.app.functionBodies
	if !room.TryAcquire(n) {
		return nil, false
	}
	if n == waitingPart {
		bodybudget.HoldBack(r.Context())
	}
	return sync.OnceFunc(func() { room.Release(n) }), true
}

// waitingRoom is how many bytes of bodies may wait.
type waitingRoom struct {
	*semaphore.Weighted
	size int64
}

func newWaitingRoom(size int64) waitingRoom {
	return waitingRoom{Weighted: semaphore.NewWeighted(size), size: size}
}
