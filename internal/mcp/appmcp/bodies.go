package appmcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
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

	// maxScanned is the most of a refused request that is read past to find out which call it is. It is what
	// this service took before calls had a limit of their own.
	maxScanned = 4 << 20

	// restOfService is left to the rest of the process, and bodyPart is the part of what remains that
	// request bodies may take. In a container of 256 MiB that is 16 MiB: a request is in memory many times
	// over while the protocol library reads it and its arguments are checked and sent on. The rest is for
	// answers, which are not counted.
	restOfService = 64 << 20
	bodyPart      = 12
	// maxBodyBudget is the budget where the container has no limit, and the most anywhere.
	maxBodyBudget = 64 << 20
	// waitingPart is how much of the budget goes to each place in the line for it: 64 places for 16 MiB. A
	// body that waits unread takes up to 128 KiB of the container in the connection's receive buffer.
	waitingPart = 256 << 10

	// bodyGrace and bodyRate are how long a body may take to arrive: 4 seconds for 1 MiB. What is in front of
	// this service takes a request in whole before it passes it on, so a slow client is not a slow body here.
	bodyGrace = 2 * time.Second
	bodyRate  = 512 << 10
	// BodyTime is the most any body may take to arrive.
	BodyTime = 5 * time.Second
)

// DefaultBodies is the budget for a container limited to limit bytes. A project gets 7 sixteenths of it, of
// the places in its line and of what taking bodies apart may use, or less, so two projects that take all they
// may leave room for a third. A user gets a quarter.
func DefaultBodies(limit int64, limited bool) *bodybudget.Budget {
	size := memlimit.Part(limit, limited, restOfService, bodyPart, 4*maxRequestBody, maxBodyBudget)
	values := size * 3 / 16
	return bodybudget.New(bodybudget.Limits{
		Shares:  bodybudget.Shares{Size: size, PerProject: size * 7 / 16, PerUser: size / 4},
		Values:  bodybudget.Shares{Size: 3 * values, PerProject: values, PerUser: values},
		Largest: maxRequestBody, MaxWaiting: int(size / waitingPart), MaxWaitingOfProject: int(size * 7 / 16 / waitingPart),
		Grace: bodyGrace, Rate: bodyRate,
	})
}

// holdBody makes room for a verified caller's request, waiting for it for as long as a call may wait for its
// turn at the gateway, and reads the request. It returns what is left of that wait and what gives the room
// back. It answers the request itself, and is false, when it cannot.
func (e *endpoint) holdBody(w http.ResponseWriter, r *http.Request, id mcpserver.Identity, caps Limits) (left time.Duration, release func(), ok bool) {
	if r.Body == nil || r.Body == http.NoBody {
		return e.d.LineWait, func() {}, true
	}
	refuse := bodyRefusal{endpoint: e, id: id, caps: caps}
	if r.ContentLength > maxRequestBody {
		refuse.tooLarge(w, r)
		return 0, nil, false
	}
	start := time.Now()
	share, refused := e.d.Bodies.Take(r.Context(), bodybudget.Ask{
		Project: string(id.Project.Tenant), User: id.Sub, Length: r.ContentLength, Until: start.Add(e.d.LineWait),
	})
	if refused != nil {
		refuse.unread(w, r, refused)
		return 0, nil, false
	}
	waited := time.Since(start)
	weighed, ok := refuse.readHeld(w, r, share)
	if !ok {
		share.Release()
		return 0, nil, false
	}
	return max(0, e.d.LineWait-waited-weighed), share.Release, true
}

// bodyRefusal answers a request that is not taken in.
type bodyRefusal struct {
	*endpoint
	id   mcpserver.Identity
	caps Limits
}

// readHeld reads the body whole and leaves it on r, and returns how long it waited for room for what the body
// will take once it is taken apart. It answers the request itself when it cannot.
func (b bodyRefusal) readHeld(w http.ResponseWriter, r *http.Request, share *bodybudget.Share) (waited time.Duration, ok bool) {
	held, err := share.Read(w, r)
	if errors.Is(err, bodybudget.ErrTooLarge) {
		writeTooLarge(w)
		return 0, false
	}
	if err != nil {
		mcpserver.WriteJSONError(w, http.StatusBadRequest, "invalid_body", "the request body could not be read")
		return 0, false
	}
	start := time.Now()
	if refused := share.Weigh(r.Context(), held); refused != nil {
		var scan callScan
		_, _ = scan.Write(held)
		answerRefused(w, scan, noRoomText(refused), func(w http.ResponseWriter) { writeNoRoom(w, refused) })
		return 0, false
	}
	r.Body = io.NopCloser(bytes.NewReader(held))
	return time.Since(start), true
}

// unread refuses a request there was no room for. It is read past to find its id, so the agent can be told
// that its call did not run: an HTTP error is the transport's, and many clients say no more of one than that
// something failed. A user who goes on calling past the ceiling on attempts gets that error and no reading.
func (b bodyRefusal) unread(w http.ResponseWriter, r *http.Request, ref *bodybudget.Refusal) {
	plain := func(w http.ResponseWriter) { writeNoRoom(w, ref) }
	var scan callScan
	if !b.tools.limits.attempt(b.id, b.d.Clock(), b.caps) || !b.d.Bodies.Drop(w, r, &scan, maxRequestBody) {
		bodybudget.Refuse(w, r, plain)
		return
	}
	answerRefused(w, scan, noRoomText(ref), plain)
}

// tooLarge refuses a request whose stated length is over the most, in the same way.
func (b bodyRefusal) tooLarge(w http.ResponseWriter, r *http.Request) {
	plain := func(w http.ResponseWriter) { writeTooLarge(w) }
	var scan callScan
	if r.ContentLength > maxScanned || !b.tools.limits.attempt(b.id, b.d.Clock(), b.caps) || !b.d.Bodies.Drop(w, r, &scan, maxScanned) {
		bodybudget.Refuse(w, r, plain)
		return
	}
	text := fmt.Sprintf("this call did not run: it is %d bytes, over the %d byte limit on the arguments of one call, so send less in one call", r.ContentLength, proxy.AppMCPMaxArgsBytes)
	answerRefused(w, scan, text, plain)
}

// answerRefused answers a tool call with a tool error that says why it did not run, and anything else with
// plain.
func answerRefused(w http.ResponseWriter, scan callScan, text string, plain func(http.ResponseWriter)) {
	id, ok := scan.toolCallID()
	if !ok {
		plain(w)
		return
	}
	answer, err := json.Marshal(struct {
		Version string              `json:"jsonrpc"`
		ID      json.RawMessage     `json:"id"`
		Result  *sdk.CallToolResult `json:"result"`
	}{"2.0", id, mcpserver.ToolError(errors.New(text))})
	if err != nil {
		plain(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(answer) // whoever has gone does not read it
}

func writeTooLarge(w http.ResponseWriter) {
	mcpserver.WriteJSONError(w, http.StatusRequestEntityTooLarge, "too_large",
		fmt.Sprintf("a request may be at most %d bytes: send less in one call", maxRequestBody))
}

// noRoomText is what a call is told that there was no room for.
func noRoomText(ref *bodybudget.Refusal) string {
	kib := ref.Limit >> 10
	switch ref.Reason {
	case bodybudget.OwnShare:
		return fmt.Sprintf("this call did not run: this user's calls already hold as much data as one user may send at once (%d KiB), so let some finish first, or send less in each", kib)
	case bodybudget.LineFull:
		return fmt.Sprintf("this call did not run: %d calls with as much data as this one are already waiting, the most this service holds, so send less in one call, or try again shortly", ref.Limit)
	}
	return fmt.Sprintf("this call did not run: this service already holds as much data as it takes in at once (%d KiB), so send less in one call, or try again shortly", kib)
}

func writeNoRoom(w http.ResponseWriter, ref *bodybudget.Refusal) {
	w.Header().Set("Retry-After", "2")
	mcpserver.WriteJSONError(w, http.StatusTooManyRequests, proxy.CodeTooManyCalls, noRoomText(ref))
}
