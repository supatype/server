package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"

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
)

// newAppBodies is the budget for a container limited to limit bytes. One user gets at most half of it.
func newAppBodies(limit int64, limited bool) *bodybudget.Budget {
	size := memlimit.Part(limit, limited, restOfGateway, bodyPart, 2*maxAppBody, maxBodyBudget)
	return bodybudget.New(bodybudget.Limits{Size: size, PerUser: size / 2, PerProject: size, Largest: maxAppBody})
}

// holdBody reads the body of an app MCP call into memory it has first been given room for, and returns what
// gives the room back. It answers the call itself, and is false, when there is no room, or the token is
// not one the project signed: a stranger must not be able to take any.
func (a *appMCP) holdBody(w http.ResponseWriter, r *http.Request) (release func(), ok bool) {
	bearer := bearerToken(r)
	if !a.carriesBody(r, bearer) {
		return func() {}, true
	}
	sub, ref := a.signedFor(bearer)
	if ref != nil {
		writeAppRefusal(w, ref)
		return nil, false
	}
	if r.ContentLength > maxAppBody {
		writeTooLarge(w, r)
		return nil, false
	}
	share, refused := a.bodies.Take("", sub, r.ContentLength)
	if refused != nil {
		bodybudget.Refuse(w, r, func() { writeBodyRefusal(w, refused) })
		return nil, false
	}
	if !readHeld(w, r, share) {
		share.Release()
		return nil, false
	}
	return share.Release, true
}

// carriesBody reports whether r is an app MCP call with a proof to check over a body.
func (a *appMCP) carriesBody(r *http.Request, bearer string) bool {
	return r.Body != nil && r.Body != http.NoBody && bearer != "" && r.Header.Get(mcpproof.Header) != "" &&
		isAppMCPRoute(r.Method, r.URL.Path) && mcpResourceOf(bearer, a.origins) == resourceApp
}

// readHeld reads the body whole and leaves it on r. It answers the call itself when it cannot, or when what
// the body will take once it is taken apart does not fit.
func readHeld(w http.ResponseWriter, r *http.Request, share *bodybudget.Share) bool {
	held, err := share.Read(w, r)
	if errors.Is(err, bodybudget.ErrTooLarge) {
		writeTooLarge(w, r)
		return false
	}
	if err != nil {
		writeAppRefusal(w, invalidBody())
		return false
	}
	if refused := share.Weigh(held); refused != nil {
		writeBodyRefusal(w, refused)
		return false
	}
	r.Body = mcpproof.NewBody(held)
	return true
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
