package gateway

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/supatype/server/internal/bodybudget"
	"github.com/supatype/server/internal/proxy"
)

// How a call takes its turn in the line and what it may count on while it has it.

// answerTimeout is how long a client may take over an answer, from its first byte. The client is the MCP,
// which reads answers whole and keeps no call for longer than this, so one that is slower has stopped
// reading and must not keep a turn others wait for.
const answerTimeout = 15 * time.Second

// turnAsk is one call asking for a turn.
type turnAsk struct {
	lane *lane
	visitor
	// wait is how long its MCP allows it to wait.
	wait time.Duration
	// again repeats the checks the call passed before it waited, on the project as it is now. It answers
	// the call itself, and is false, when one of them refuses it. Nil means there are none.
	again func() bool
	// hookRan reports whether a hook that runs before the write has been called. Nil means there is none.
	hookRan func() bool
	// unread is true when the call's body may still be on its connection.
	unread bool
}

// refuse answers a call that got no turn.
func (k turnAsk) refuse(w http.ResponseWriter, r *http.Request, ref *laneRefusal) {
	answer := func(w http.ResponseWriter) { writeLaneRefusal(w, k.lane, ref, k.hookRan != nil && k.hookRan()) }
	if k.unread {
		bodybudget.Refuse(w, r, answer)
		return
	}
	answer(w)
}

// inTurn runs a call once it has its turn, or answers why it has none.
//
// A call may be given up while it waits. Once it has its turn it is not tied to its client any more:
// PostgREST and a function go on when their client leaves, so the turn is held until they are done, and a
// write that is committed still gets its after hook. PostgREST may take as long as the project's statement
// timeout, up to 10 minutes on some plans, and no shorter limit is set here: a turn given back sooner would
// let one more call in on top of those it still works on. The other paths have a budget of their own.
func (a *appMCP) inTurn(w http.ResponseWriter, r *http.Request, ask turnAsk, run func(http.ResponseWriter, *http.Request)) {
	turn, refused := ask.lane.enter(r.Context(), ask.visitor, a.projectCaps(r), ask.wait)
	if refused != nil {
		ask.refuse(w, r, refused)
		return
	}
	defer turn.leave()
	if turn.waited && ask.again != nil && !ask.again() {
		return
	}
	answer := &timedAnswer{ResponseWriter: w, limit: ask.lane.maxAnswer}
	run(answer, r.WithContext(context.WithoutCancel(r.Context())))
	answer.end(r)
}

// timedAnswer gives the client so long to take an answer, from when it starts. A client that stops reading
// would otherwise hold the call in a write, and its turn with it, for ever.
type timedAnswer struct {
	http.ResponseWriter
	limit   time.Duration
	started bool
	// whole is true when the client has all of the answer once it is sent: it states its length or has no body.
	whole bool
}

// Unwrap lets http.ResponseController reach the writer underneath.
func (t *timedAnswer) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func (t *timedAnswer) start() {
	if !t.started {
		t.started = true
		_ = http.NewResponseController(t.ResponseWriter).SetWriteDeadline(time.Now().Add(t.limit))
	}
}

func (t *timedAnswer) WriteHeader(status int) {
	t.start()
	t.whole = status == http.StatusNoContent || t.Header().Get("Content-Length") != ""
	t.ResponseWriter.WriteHeader(status)
}

func (t *timedAnswer) Write(p []byte) (int, error) {
	t.start()
	return t.ResponseWriter.Write(p)
}

// end sends the answer and takes the limit off, for what may still follow in the request: an after hook runs
// once the turn is given back, for up to 30 seconds. The server's own limit on writing applies again, from now.
//
// Only an answer the client then has all of is sent here. Any other ends with the request, and one the
// gateway wrote itself has its length worked out there.
func (t *timedAnswer) end(r *http.Request) {
	if !t.started {
		return
	}
	conn := http.NewResponseController(t.ResponseWriter)
	if t.whole {
		_ = conn.Flush() // a client that has gone does not read it
	}
	var limit time.Time
	if srv, ok := r.Context().Value(http.ServerContextKey).(*http.Server); ok && srv.WriteTimeout > 0 {
		limit = time.Now().Add(srv.WriteTimeout)
	}
	_ = conn.SetWriteDeadline(limit)
}

// waitAllowed is how long r's MCP says it may wait (proxy.AppMCPLineWaitHeader). The lane holds it to its
// own longest wait.
func waitAllowed(r *http.Request) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(r.Header.Get(proxy.AppMCPLineWaitHeader)))
	if err != nil || seconds < 1 {
		return proxy.AppMCPLineShortWait
	}
	return time.Duration(min(seconds, int(proxy.AppMCPLineWait/time.Second))) * time.Second
}

type waitLeftKey struct{}

// waitLeft is what is left of the wait r is allowed: all of it, less what its body waited for room (holdBody).
func waitLeft(r *http.Request) time.Duration {
	if left, ok := r.Context().Value(waitLeftKey{}).(time.Duration); ok {
		return left
	}
	return waitAllowed(r)
}

// notAdmitted is what every route checks first, asked again: the app MCP is on, and the token and its
// session are good. It is nil when they are.
func (a *appMCP) notAdmitted(r *http.Request) *appRefusal {
	if _, on := a.app(r); !on {
		return appOff()
	}
	_, ref := a.authenticate(r, bearerToken(r))
	return ref
}

// stillAdmitted is notAdmitted, answering the refusal itself.
func (a *appMCP) stillAdmitted(w http.ResponseWriter, r *http.Request) bool {
	ref := a.notAdmitted(r)
	if ref != nil {
		writeAppRefusal(w, ref)
	}
	return ref == nil
}

// changedWhileWaiting refuses a call that was made ready for a project that has since been pushed again.
func changedWhileWaiting() *appRefusal {
	ref := notExposed(http.StatusConflict, "")
	ref.message = "what the app exposes changed while this call waited, so look at the tools again and send it again"
	return ref
}

// waitingData is a data call on its way through the hooks to PostgREST, where it takes its turn.
type waitingData struct {
	app    *appMCP
	caller appCaller
	call   *dataCall
	// from is the call as it came in, with its body at hand to be judged again.
	from   *http.Request
	wait   time.Duration
	hooked bool
}

type waitingDataKey struct{}

func waitingDataOf(r *http.Request) *waitingData {
	d, _ := r.Context().Value(waitingDataKey{}).(*waitingData)
	return d
}

// noteBeforeHook records that a before hook is being called for an app MCP write, or for one a function makes
// for an app MCP call.
func noteBeforeHook(r *http.Request) {
	if d := waitingDataOf(r); d != nil {
		d.hooked = true
	}
	if f := functionRunOf(r); f != nil {
		f.hooked = true
	}
}

// admitBody judges a request to the project's API before its body is read and a hook runs for it. A write the
// line has no place for is refused here, and not after its hook. It answers the refusal itself, and is false
// then. Any other request goes straight through.
func admitBody(w http.ResponseWriter, r *http.Request) bool {
	if f := functionRunOf(r); f != nil {
		return f.holdBody(w, r)
	}
	d := waitingDataOf(r)
	if d == nil {
		return true
	}
	ref := d.app.line.rest.noPlace(d.caller.sub, d.app.projectCaps(r))
	if ref != nil {
		writeLaneRefusal(w, d.app.line.rest, ref, false)
	}
	return ref == nil
}

// dataInTurn puts an app MCP call, and what a function asks for while it serves one, in the line for
// PostgREST. It sits inside the hooks and the response cache, so a turn is held for as long as PostgREST
// works and no longer: not for a slow hook, and not for an answer that was cached. Any other request goes
// straight through.
func dataInTurn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f := functionRunOf(r); f != nil {
			f.inTurn(w, r, next)
			return
		}
		d := waitingDataOf(r)
		if d == nil {
			next.ServeHTTP(w, r)
			return
		}
		ask := turnAsk{
			lane: d.app.line.rest, visitor: visitor{sub: d.caller.sub}, wait: d.wait,
			again:   func() bool { return d.again(w) },
			hookRan: func() bool { return d.hooked },
		}
		d.app.inTurn(w, r, ask, func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(&upstreamAnswer{ResponseWriter: w}, r)
		})
	})
}

// again judges the call once more, and answers the refusal, saying so when the before hook had run.
func (d *waitingData) again(w http.ResponseWriter) bool {
	ref := d.refusedNow()
	if ref == nil {
		return true
	}
	ref.hookRan = d.hooked
	writeAppRefusal(w, ref)
	return false
}

// refusedNow judges the call as serveData did. What is sent on was made from the first judgement, so a push
// that changed which fields it reads refuses it.
func (d *waitingData) refusedNow() *appRefusal {
	if ref := d.app.notAdmitted(d.from); ref != nil {
		return ref
	}
	app, _ := d.app.app(d.from)
	call, ref := checkAppData(d.from, app, d.app.restSchema(d.from), d.caller.scopes)
	if ref == nil && call.addSelect != d.call.addSelect {
		return changedWhileWaiting()
	}
	return ref
}

// upstreamAnswer passes an upstream's answer on to a client that may have gone. It takes off the mark only
// the gateway may set, and hides a failed write, which would end the call before the upstream is done.
type upstreamAnswer struct {
	http.ResponseWriter
	gone bool
}

// Unwrap lets http.ResponseController reach the writer underneath.
func (u *upstreamAnswer) Unwrap() http.ResponseWriter { return u.ResponseWriter }

func (u *upstreamAnswer) WriteHeader(status int) {
	u.Header().Del(proxy.AppMCPLineRefusedHeader)
	u.ResponseWriter.WriteHeader(status)
}

func (u *upstreamAnswer) Write(p []byte) (int, error) {
	if !u.gone {
		_, err := u.ResponseWriter.Write(p)
		u.gone = err != nil
	}
	return len(p), nil
}
