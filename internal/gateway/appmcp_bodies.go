package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/supatype/server/internal/bodybudget"
	"github.com/supatype/server/internal/mcpproof"
	"github.com/supatype/server/internal/memlimit"
)

// The proof covers a call's body, so the body is read before anything else about the call is known. This is
// where it gets the memory for that: one budget for every app MCP call of the process, running or waiting.

const (
	// restOfGateway is left to the rest of the server, and bodyPart is the part of what remains that bodies
	// may take. Measured in a container of 64 MiB (a budget of 4 MiB): a held body is in memory several times
	// over while it is judged, shown to a hook and sent on.
	restOfGateway = 32 << 20
	bodyPart      = 8
	// maxBodyBudget is the budget where the container has no limit, and the most anywhere.
	maxBodyBudget = 64 << 20
	// waitingPart is how much of the budget goes to each place in the line for it: 32 places for 4 MiB, which
	// is one user's burst of 30. A body that waits unread takes up to 128 KiB of the container all the same,
	// in the connection's receive buffer.
	waitingPart = 128 << 10

	// bodyGrace and bodyRate are how long a body may take to arrive: a second for 1 MiB. The only client that
	// gets this far is the MCP, which is in the same cluster and has the whole body before it calls.
	bodyGrace = 500 * time.Millisecond
	bodyRate  = 2 << 20
)

// newAppBodies is the budget for a container limited to limit bytes. One user gets at most half of it, and
// what one body's values take once it is taken apart is bounded to as much again, for one such body at a
// time: that is where most of the memory goes.
func newAppBodies(limit int64, limited bool) *bodybudget.Budget {
	size := memlimit.Part(limit, limited, restOfGateway, bodyPart, 2*maxAppBody, maxBodyBudget)
	return bodybudget.New(bodybudget.Limits{
		Shares:  bodybudget.Shares{Size: size, PerProject: size, PerUser: size / 2},
		Values:  bodybudget.Shares{PerUser: size / 2},
		Largest: maxAppBody, MaxWaiting: int(size / waitingPart), Grace: bodyGrace, Rate: bodyRate,
	})
}

// holdBody reads the body of an app MCP call into memory it has first been given room for, waiting for that
// room as a call waits for its turn, and out of the same time. It returns the call with its body at hand and
// what gives the room back. It answers the call itself, and is false, when there is no room, or the token is
// not one the project signed: a stranger must not be able to take any.
func (a *appMCP) holdBody(w http.ResponseWriter, r *http.Request) (held *http.Request, release func(), ok bool) {
	bearer := bearerToken(r)
	if !a.carriesBody(r, bearer) {
		return r, func() {}, true
	}
	token, ref := a.checkSigned(bearer)
	if ref != nil {
		writeAppRefusal(w, ref)
		return nil, nil, false
	}
	if r.ContentLength > maxAppBody {
		bodybudget.Refuse(w, r, func(w http.ResponseWriter) { writeTooLarge(w, r) })
		return nil, nil, false
	}
	allowed, start := waitAllowed(r), time.Now()
	share, refused := a.bodies.Take(r.Context(), bodybudget.Ask{User: token.sub, Length: r.ContentLength, Until: start.Add(allowed)})
	if refused != nil {
		bodybudget.Refuse(w, r, func(w http.ResponseWriter) { writeBodyRefusal(w, refused, false) })
		return nil, nil, false
	}
	waited := time.Since(start)
	r = r.WithContext(context.WithValue(r.Context(), signedBearerKey{}, token))
	weighed, ok := readHeld(w, r, share)
	if !ok {
		share.Release()
		return nil, nil, false
	}
	left := max(0, allowed-waited-weighed)
	return r.WithContext(context.WithValue(r.Context(), waitLeftKey{}, left)), share.Release, true
}

// carriesBody reports whether r is an app MCP call with a proof to check over a body.
func (a *appMCP) carriesBody(r *http.Request, bearer string) bool {
	return r.Body != nil && r.Body != http.NoBody && bearer != "" && r.Header.Get(mcpproof.Header) != "" &&
		isAppMCPRoute(r.Method, r.URL.Path) && mcpResourceOf(bearer, a.origins) == resourceApp
}

// readHeld reads the body whole and leaves it on r, and returns how long it waited for room for what the body
// will take once it is taken apart. It answers the call itself when it cannot.
func readHeld(w http.ResponseWriter, r *http.Request, share *bodybudget.Share) (waited time.Duration, ok bool) {
	held, err := share.Read(w, r)
	if errors.Is(err, bodybudget.ErrTooLarge) {
		writeTooLarge(w, r)
		return 0, false
	}
	if err != nil {
		writeAppRefusal(w, invalidBody())
		return 0, false
	}
	start := time.Now()
	if refused := share.Weigh(r.Context(), held); refused != nil {
		writeBodyRefusal(w, refused, false)
		return 0, false
	}
	r.Body = mcpproof.NewBody(held)
	return time.Since(start), true
}

// writeTooLarge refuses a body over the most any app MCP call may send, in the words of its route.
func writeTooLarge(w http.ResponseWriter, r *http.Request) {
	if isAppToolPath(r.URL.Path) {
		writeInvalidInput(w, invalidAt("", "the arguments are over %d bytes", maxToolBody))
		return
	}
	writeAppRefusal(w, bodyTooLarge())
}

func bodyTooLarge() *appRefusal {
	ref := invalidBody()
	ref.message = fmt.Sprintf("the request body is over %d bytes", maxAppBody)
	return ref
}

// bodyBytes is r's body, without a copy when it is already held. It can be asked for more than once then.
func bodyBytes(r *http.Request, limit int64) ([]byte, error) {
	if held, ok := r.Body.(*mcpproof.Body); ok {
		return held.Bytes(), nil
	}
	return io.ReadAll(io.LimitReader(r.Body, limit+1))
}
