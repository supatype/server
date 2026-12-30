package gateway

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/supatype/server/internal/proxy"
)

// How a call takes its turn in the line and what it may count on while it has it.

// appWorkTimeout is the longest a call keeps its turn. It is past the point where any MCP still listens, so
// it never cuts off work whose answer somebody waits for; the paths that have a shorter budget of their
// own (functions, transactions) keep to it.
const appWorkTimeout = 30 * time.Second

// turnAsk is one call asking for a turn.
type turnAsk struct {
	lane *lane
	sub  string
	// wait is how long its MCP allows it to wait.
	wait time.Duration
	// again repeats the checks the call passed before it waited, on the project as it is now. It answers
	// the call itself, and is false, when one of them refuses it.
	again func() bool
	// hookRan reports whether a hook that runs before the write has been called. Nil means there is none.
	hookRan func() bool
}

// inTurn runs a call once it has its turn, or answers why it has none.
//
// A call may be given up while it waits. Once it has its turn it is not tied to its client any more:
// PostgREST and a function go on when their client leaves, so the turn is held until they are done, and a
// write that is committed still gets its after hook.
func (a *appMCP) inTurn(w http.ResponseWriter, r *http.Request, ask turnAsk, run func(*http.Request)) {
	turn, refused := ask.lane.enter(r.Context(), ask.sub, a.projectCaps(r), ask.wait)
	if refused != nil {
		writeLaneRefusal(w, ask.lane, refused, ask.hookRan != nil && ask.hookRan())
		return
	}
	defer turn.leave()
	if turn.waited && !ask.again() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), appWorkTimeout)
	defer cancel()
	run(r.WithContext(ctx))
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

// stillAdmitted is what every route checks first, asked again: the app MCP is on, and the token and its
// session are good. It answers the refusal itself.
func (a *appMCP) stillAdmitted(w http.ResponseWriter, r *http.Request) bool {
	if _, on := a.app(r); !on {
		writeAppOff(w)
		return false
	}
	if _, ref := a.authenticate(r, bearerToken(r)); ref != nil {
		writeAppRefusal(w, ref)
		return false
	}
	return true
}

// changedWhileWaiting refuses a call that was made ready for a project that has since been pushed again.
func changedWhileWaiting(w http.ResponseWriter) {
	ref := notExposed(http.StatusConflict, "")
	ref.message = "what the app exposes changed while this call waited, so look at the tools again and send it again"
	writeAppRefusal(w, ref)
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

// noteBeforeHook records that a before hook is being called for an app MCP write.
func noteBeforeHook(r *http.Request) {
	if d := waitingDataOf(r); d != nil {
		d.hooked = true
	}
}

// dataInTurn puts an app MCP call in the line for PostgREST. It sits inside the hooks and the response
// cache, so a turn is held for as long as PostgREST works and no longer: not for a slow hook, and not for
// an answer that was cached. Any other request goes straight through.
func dataInTurn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := waitingDataOf(r)
		if d == nil {
			next.ServeHTTP(w, r)
			return
		}
		ask := turnAsk{
			lane: d.app.line.rest, sub: d.caller.sub, wait: d.wait,
			again:   func() bool { return d.again(w) },
			hookRan: func() bool { return d.hooked },
		}
		d.app.inTurn(w, r, ask, func(r *http.Request) { next.ServeHTTP(&upstreamAnswer{ResponseWriter: w}, r) })
	})
}

// again judges the call as serveData did. What is sent on was made from the first judgement, so a push that
// changed which fields it reads refuses it.
func (d *waitingData) again(w http.ResponseWriter) bool {
	if !d.app.stillAdmitted(w, d.from) {
		return false
	}
	app, _ := d.app.app(d.from)
	call, ref := checkAppData(d.from, app, d.app.restSchema(d.from), d.caller.scopes)
	if ref != nil {
		writeAppRefusal(w, ref)
		return false
	}
	if call.addSelect != d.call.addSelect {
		changedWhileWaiting(w)
		return false
	}
	return true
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
