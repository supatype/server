// Package platform is the cloud tenant gateway: the layer a hosted project's
// traffic passes through so the platform knows the project is alive and who to
// bill for it.
//
// Everything here is best-effort and must fail open. A customer's API call is
// not allowed to slow down, fail, or leak information because the platform's own
// bookkeeping is having a bad day.
package platform

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/platform/async"
	"github.com/supatype/server/internal/platform/controlplane"
	"github.com/supatype/server/internal/platform/mau"
	"github.com/supatype/server/internal/platform/robots"
	"github.com/supatype/server/internal/utilities"
)

const (
	// activityTimeout bounds the activity report. It sits beside a request being
	// served, so it gets a fraction of a request budget and no more.
	activityTimeout = 200 * time.Millisecond
	// orgLookupTimeout bounds the organisation lookup.
	orgLookupTimeout = 150 * time.Millisecond
	// tallyTimeout bounds the write to the keyspace.
	tallyTimeout = 50 * time.Millisecond
	// holdTimeout bounds a sign-in hold question. It is only asked on a sign-in,
	// and the second question, about one person, reads a month of day-sets.
	holdTimeout = 500 * time.Millisecond

	// asyncWorkers caps how much of the control plane this process can occupy at
	// once, and asyncDepth is the burst it absorbs before shedding. Both exist
	// because this work used to be an unbounded goroutine per request: when the
	// control plane slowed down, every arrival started another one.
	asyncWorkers = 4
	asyncDepth   = 256

	// captureLimit bounds how much of an auth response is buffered to find the
	// user object. The whole body used to be held in memory with no ceiling, so
	// a large response was a per-request allocation an attacker could choose.
	captureLimit = 64 << 10
)

// Gateway is the tenant metering middleware.
type Gateway struct {
	tenantID string
	salt     string
	policy   robots.Policy
	control  *controlplane.Client
	orgs     *controlplane.OrgCache
	// holds is nil where the organisation is never held, which keeps sign-ins
	// exactly as they were.
	holds    *controlplane.HoldCache
	recorder mau.Recorder
	queue    *async.Queue
	refusals refusalLog
}

// refusalWarnEvery is how often a refused control plane call is logged at warn.
// Activity is reported on every request, so logging each refusal would flood.
const refusalWarnEvery = time.Minute

// refusalLog says, at warn and at most once per refusalWarnEvery, that the
// control plane is refusing this gateway's calls. Those calls used to fail at
// debug, so a gateway with no signing key lost all of its activity and MAU and
// nothing showed it. Other failures are transient and stay at debug.
type refusalLog struct {
	mu   sync.Mutex
	last time.Time
}

func (l *refusalLog) report(what string, err error) {
	if !errors.Is(err, controlplane.ErrRefused) {
		logrus.WithError(err).Debug("platform: " + what + " failed")
		return
	}
	if !l.due(time.Now()) {
		return
	}
	logrus.WithError(err).Warn("platform: the control plane refused the " + what +
		"; check this gateway's SUPATYPE_INTERNAL_HMAC_SECRET")
}

// due reports whether a warning may be logged now, and if so marks it logged.
func (l *refusalLog) due(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() && now.Sub(l.last) < refusalWarnEvery {
		return false
	}
	l.last = now
	return true
}

// New builds the gateway from configuration, or returns nil when metering is
// switched off, which it is everywhere except a hosted tenant pod.
func New(cfg *config.Config, store mau.Store) *Gateway {
	if !cfg.CloudActivityEnabled.Bool() {
		return nil
	}

	base := strings.TrimRight(strings.TrimSpace(cfg.CloudActivityURL), "/")
	if base == "" {
		base = strings.TrimRight(config.DefaultCloudActivityURL, "/")
	}
	client := &controlplane.Client{
		BaseURL: base,
		Secret:  cfg.InternalHMACSecret,
		HTTP:    &http.Client{Timeout: orgLookupTimeout},
	}

	holdClient := &controlplane.Client{
		BaseURL: base,
		Secret:  cfg.InternalHMACSecret,
		HTTP:    &http.Client{Timeout: holdTimeout},
	}

	g := &Gateway{
		tenantID: strings.TrimSpace(cfg.ManagedProjectRef),
		salt:     cfg.MAUEmailSalt,
		policy:   robots.Policy{NonProd: cfg.NonProd.Bool(), BlockBots: cfg.BlockBotUA.Bool()},
		control:  client,
		recorder: mau.Recorder{Store: store, Salt: cfg.MAUEmailSalt},
		queue:    async.New(asyncWorkers, asyncDepth),
	}
	g.orgs = &controlplane.OrgCache{Lookup: client, OnFailure: func(_ string, err error) {
		g.refusals.report("org lookup", err)
	}}
	g.holds = &controlplane.HoldCache{Lookup: holdClient, OnFailure: func(_ string, err error) {
		g.refusals.report("sign-in hold check", err)
	}}
	return g
}

// Wrap puts the gateway in front of next. A nil Gateway is the disabled case and
// returns next untouched, so the caller does not need to ask.
func (g *Gateway) Wrap(next http.Handler) http.Handler {
	if g == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.policy.Handle(w, r) {
			return
		}
		g.reportActivity(r)

		if !strings.HasPrefix(r.URL.Path, "/auth/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		g.serveAuthAndTally(w, r, next)
	})
}

// Close stops the background workers and waits for queued work.
func (g *Gateway) Close() {
	if g == nil {
		return
	}
	g.queue.Close()
}

// Dropped is how much background work has been shed. Non-zero means the
// telemetry is incomplete, not that anything is broken for the customer.
func (g *Gateway) Dropped() int64 {
	if g == nil {
		return 0
	}
	return g.queue.Dropped()
}

// countsAsActivity reports whether a request is somebody using the project.
//
// Crawlers and speculative prefetches are not people, and health probes are the
// platform talking to itself. Counting any of them would keep an idle project
// awake and bill for it.
func countsAsActivity(r *http.Request) bool {
	switch r.URL.Path {
	case "/health", "/healthz":
		return false
	}
	return !robots.IsBot(r.UserAgent()) && !robots.IsPrefetch(r)
}

// reportActivity tells the control plane the project is being used, off the
// request path.
func (g *Gateway) reportActivity(r *http.Request) {
	if g.tenantID == "" || !countsAsActivity(r) {
		return
	}
	tenantID := g.tenantID
	g.queue.Submit(func() {
		ctx, cancel := context.WithTimeout(context.Background(), activityTimeout)
		defer cancel()
		if err := g.control.TouchActivity(ctx, tenantID); err != nil {
			g.refusals.report("activity touch", err)
		}
	})
}

// serveAuthAndTally serves an auth request and, if it was a successful sign-in,
// counts the user.
//
// The response is streamed to the caller as it is written; the copy kept here is
// only so the user object can be read afterwards. The customer never waits for
// the tally. A sign-in while the organisation takes no new users is the one
// exception (signin_hold.go).
func (g *Gateway) serveAuthAndTally(w http.ResponseWriter, r *http.Request, next http.Handler) {
	eligible := mau.Eligible(r.Method, r.URL.Path, utilities.GrantType(r))
	if eligible && g.signInsHeld(r.Context()) {
		g.serveHeldSignIn(w, r, next)
		return
	}
	recorder := &boundedRecorder{ResponseWriter: w, status: http.StatusOK, limit: captureLimit}
	next.ServeHTTP(recorder, r)

	if recorder.status < 200 || recorder.status >= 300 || !eligible {
		return
	}
	user, ok := userFromAuthResponse(recorder)
	if !ok {
		return
	}
	g.tally(user)
}

// userFromAuthResponse pulls the user object out of a captured auth response.
func userFromAuthResponse(recorder *boundedRecorder) (map[string]any, bool) {
	if recorder.truncated {
		// Parsing a truncated body would fail anyway, and guessing would be worse
		// than missing one tally.
		logrus.Debug("platform: auth response exceeded the capture limit, tally skipped")
		return nil, false
	}
	return userFromBody(recorder.body.Bytes())
}

// tally resolves the organisation and records the user, off the request path.
func (g *Gateway) tally(user map[string]any) {
	if g.tenantID == "" {
		return
	}
	projectRef := mau.ProjectRef(g.tenantID)
	g.queue.Submit(func() {
		ctx, cancel := context.WithTimeout(context.Background(), orgLookupTimeout+tallyTimeout)
		defer cancel()

		orgID, ok := g.orgs.Resolve(ctx, projectRef)
		if !ok {
			return
		}
		if err := g.recorder.Record(ctx, orgID, projectRef, user); err != nil {
			logrus.WithError(err).Debug("platform: MAU tally not recorded")
		}
	})
}

// boundedRecorder passes a response through to the client while keeping a capped
// copy of the body.
//
// The cap is the point. The previous version buffered the whole body with no
// ceiling, on every successful auth request, to read one small object out of it.
type boundedRecorder struct {
	http.ResponseWriter
	status    int
	body      bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedRecorder) WriteHeader(code int) {
	b.status = code
	b.ResponseWriter.WriteHeader(code)
}

func (b *boundedRecorder) Write(p []byte) (int, error) {
	if remaining := b.limit - b.body.Len(); remaining > 0 {
		if len(p) > remaining {
			b.body.Write(p[:remaining])
			b.truncated = true
		} else {
			b.body.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return b.ResponseWriter.Write(p)
}

// Flush forwards to the underlying writer when it supports it. Without this, a
// streaming auth response would be buffered by the wrapper rather than reaching
// the client as it is produced.
func (b *boundedRecorder) Flush() {
	_ = http.NewResponseController(b.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the writer underneath.
func (b *boundedRecorder) Unwrap() http.ResponseWriter { return b.ResponseWriter }
