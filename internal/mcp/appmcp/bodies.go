package appmcp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/supatype/server/internal/bodybudget"
	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/memlimit"
	"github.com/supatype/server/internal/proxy"
)

// Many projects share one replica of this service, so what their requests hold in memory is bounded over
// all of them, and one project or one user gets only a part.

const (
	// maxRequestBody is the most one request may weigh: a call's arguments with room for the protocol's
	// envelope around them.
	maxRequestBody = proxy.AppMCPMaxArgsBytes + 64<<10

	// restOfService is left to the rest of the process, and bodyPart is the part of what remains that
	// request bodies may take. In a container of 256 MiB that is 16 MiB, and the service was measured at 134
	// MiB with all of it in use: a request is in memory many times over while the protocol library reads it
	// and its arguments are checked and sent on. The rest is for answers, which are not counted.
	restOfService = 64 << 20
	bodyPart      = 12
	// maxBodyBudget is the budget where the container has no limit, and the most anywhere.
	maxBodyBudget = 64 << 20
)

// DefaultBodies is the budget for a container limited to limit bytes. A project gets at most half of it,
// and a user at most half of that.
func DefaultBodies(limit int64, limited bool) *bodybudget.Budget {
	size := memlimit.Part(limit, limited, restOfService, bodyPart, 4*maxRequestBody, maxBodyBudget)
	return bodybudget.New(bodybudget.Limits{Size: size, PerProject: size / 2, PerUser: size / 4, Largest: maxRequestBody})
}

// holdBody makes room for a verified caller's request, reads it, and returns what gives the room back. It
// answers the request itself, and is false, when it cannot. That answer is the transport's and not a tool's:
// which call it belongs to is in the body.
func (e *endpoint) holdBody(w http.ResponseWriter, r *http.Request, id mcpserver.Identity) (release func(), ok bool) {
	if r.Body == nil || r.Body == http.NoBody {
		return func() {}, true
	}
	if r.ContentLength > maxRequestBody {
		writeTooLarge(w)
		return nil, false
	}
	share, refused := e.d.Bodies.Take(string(id.Project.Tenant), id.Sub, r.ContentLength)
	if refused != nil {
		bodybudget.Refuse(w, r, func() { writeNoRoom(w, refused) })
		return nil, false
	}
	if !readHeld(w, r, share) {
		share.Release()
		return nil, false
	}
	return share.Release, true
}

// readHeld reads the body whole and leaves it on r, or answers the request and is false.
func readHeld(w http.ResponseWriter, r *http.Request, share *bodybudget.Share) bool {
	held, err := share.Read(w, r)
	if errors.Is(err, bodybudget.ErrTooLarge) {
		writeTooLarge(w)
		return false
	}
	if err != nil {
		mcpserver.WriteJSONError(w, http.StatusBadRequest, "invalid_body", "the request body could not be read")
		return false
	}
	if refused := share.Weigh(held); refused != nil {
		writeNoRoom(w, refused)
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(held))
	return true
}

func writeTooLarge(w http.ResponseWriter) {
	mcpserver.WriteJSONError(w, http.StatusRequestEntityTooLarge, "too_large",
		fmt.Sprintf("a request may be at most %d bytes: send less in one call", maxRequestBody))
}

func writeNoRoom(w http.ResponseWriter, ref *bodybudget.Refusal) {
	who := "this service already holds"
	if ref.OwnShare {
		who = "this user's calls already hold"
	}
	w.Header().Set("Retry-After", "2")
	mcpserver.WriteJSONError(w, http.StatusTooManyRequests, proxy.CodeTooManyCalls,
		fmt.Sprintf("this call did not run: %s as much data as it takes in at once (%d KiB), so let some calls finish, or send less in each", who, ref.Limit>>10))
}
