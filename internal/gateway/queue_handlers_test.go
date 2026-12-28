package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/schedules"
	"github.com/supatype/server/internal/schedules/spec"
)

// handlerStore is queues.config naming these functions as handlers.
type handlerStore []string

func (h handlerStore) Queues(context.Context) ([]schedules.Queue, error) {
	out := make([]schedules.Queue, 0, len(h))
	for _, fn := range h {
		out = append(out, schedules.Queue{Name: "q_" + fn, Visibility: time.Second, Handler: schedules.QueueHandler{Function: fn}})
	}
	return out, nil
}

func (handlerStore) Receive(context.Context, string, string, int) ([]schedules.Message, error) {
	return nil, nil
}

func (handlerStore) Settle(context.Context, string, string, []schedules.Ack) ([]schedules.Unsettled, error) {
	return nil, nil
}

func (handlerStore) Release(context.Context, string, string) error { return nil }

func (handlerStore) Delay(_ context.Context, after string, _ time.Duration) (string, bool, error) {
	return after, true, nil
}

type idleLeader struct{}

func (idleLeader) TryAcquire(context.Context) (schedules.Lease, error) { return nil, nil }

type idleInvoker struct{}

func (idleInvoker) Invoke(context.Context, *spec.Job, time.Time) schedules.Result {
	return schedules.Result{}
}

// withHandlers is a schedules service, never leading, whose queues have these handlers.
func withHandlers(functions ...string) DepsOption {
	return WithSchedules(schedules.New(schedules.Deps{
		Leader: idleLeader{}, Invoker: idleInvoker{},
		Queues: schedules.QueueDeps{Store: handlerStore(functions)},
	}))
}

type handlerRig struct {
	*rig
	worker *functionWorker
}

func newHandlerRig(t *testing.T) handlerRig {
	t.Helper()
	worker := newFunctionWorker(t)
	r := newRigWith(t, "dev", nil, []DepsOption{withHandlers("send-welcome", "admin")},
		withFunctionsDir("/project/functions"),
		func(c *config.Config) { c.FunctionsWorkerURL = worker.srv.URL })
	return handlerRig{rig: r, worker: worker}
}

func withBearer(token string) func(*http.Request) {
	return func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+token) }
}

// Every spelling of a route to a handler's function is refused to a caller without the service role
// key, whatever the method, and the worker hears nothing of it.
func TestAQueueHandlerRefusesOutsideCalls(t *testing.T) {
	targets := []string{
		"/functions/v1/send-welcome",
		"/functions/v1/send-welcome/",
		"/functions/v1/send-welcome/sub/path",
		"/functions/v1/send-welcome?x=1",
		"/functions/v1//send-welcome",
		"/functions/v1/functions/v1/send-welcome",
		"/functions/v1/functions/v1//send-welcome",
		"/functions/v1/functions/v1send-welcome",
		"/functions/v1/send%2Dwelcome",
		"/functions/v1/%73end-welcome",
		"/functions/v1/send-welcome%2Fsub",
		"/functions/v1/admin",
		"/functions/v1/admin/orders/42",
	}
	methods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions}
	r := newHandlerRig(t)
	for _, target := range targets {
		for _, method := range methods {
			for name, mutate := range map[string]func(*http.Request){"no key": nil, "another token": withBearer("not-the-key")} {
				rec := r.do(method, target, mutate)
				if rec.Code != http.StatusForbidden {
					t.Errorf("%s %s (%s): status = %d, want 403 (%s)", method, target, name, rec.Code, rec.Body.String())
				}
			}
		}
	}
	if calls := r.worker.seen(); len(calls) != 0 {
		t.Errorf("the worker was called %d times, first %s %s", len(calls), calls[0].method, calls[0].path)
	}
}

func TestAQueueHandlerRefusalSaysWhy(t *testing.T) {
	rec := newHandlerRig(t).do(http.MethodPost, "/functions/v1/send-welcome", nil)
	body := rec.Body.String()
	if !strings.Contains(body, `"queue_handler"`) || !strings.Contains(body, "service role key") {
		t.Errorf("body = %s, want the queue_handler code and the reason", body)
	}
}

func TestAQueueHandlerTakesTheServiceRoleKey(t *testing.T) {
	r := newHandlerRig(t)
	rec := r.do(http.MethodPost, "/functions/v1/send-welcome/sub", asServiceRole)
	if rec.Code != http.StatusOK || len(r.worker.seen()) != 1 {
		t.Fatalf("status = %d, %d calls, want the worker called once", rec.Code, len(r.worker.seen()))
	}
}

// A function that works no queue is not touched, a name differing only in case included: the worker
// routes by the exact name, so that is another function.
func TestOtherFunctionsAreNotRefused(t *testing.T) {
	r := newHandlerRig(t)
	targets := []string{"/functions/v1/ping", "/functions/v1/Send-Welcome", "/functions/v1/send-welcome-2", "/functions/v1/ping/send-welcome"}
	for _, target := range targets {
		if rec := r.do(http.MethodPost, target, nil); rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200 (%s)", target, rec.Code, rec.Body.String())
		}
	}
}

// The Studio proxy calls the functions route in process, with whatever it forwards the caller as.
func TestTheStudioProxyReachesAHandlerOnlyAsTheServiceRole(t *testing.T) {
	r := newHandlerRig(t)
	if rec := r.do(http.MethodGet, "/studio/proxy/functions/v1/send-welcome", nil); rec.Code < http.StatusBadRequest {
		t.Errorf("with no session: status = %d, want a refusal", rec.Code)
	}
	if calls := r.worker.seen(); len(calls) != 0 {
		t.Fatalf("the worker was called with no session: %s", calls[0].path)
	}
	rec := r.do(http.MethodGet, "/studio/proxy/functions/v1/send-welcome", asStudioAdmin(t))
	if rec.Code != http.StatusOK || len(r.worker.seen()) != 1 {
		t.Errorf("an admin's elevated call: status = %d (%s)", rec.Code, rec.Body.String())
	}
}

// scheduleSpellings is every way a caller might write the scheduler's mark.
var scheduleSpellings = []string{"X-Supatype-Schedule", "x-supatype-schedule", "X-SUPATYPE-SCHEDULE", "X_Supatype_Schedule", "x_supatype-schedule"}

// forgeSchedule sets every spelling, one of them twice and one in the map as written.
func forgeSchedule(req *http.Request) {
	for _, name := range scheduleSpellings {
		req.Header.Add(name, "nightly")
	}
	req.Header.Add(schedules.ScheduleHeader, "queue:q")
	req.Header["x-supatype-schedule"] = []string{"raw"}
}

func scheduleMarks(h http.Header) []string {
	var found []string
	for name := range h {
		if strings.EqualFold(strings.ReplaceAll(name, "_", "-"), schedules.ScheduleHeader) {
			found = append(found, name)
		}
	}
	return found
}

// Outside calls to a function that works no queue go through, without the scheduler's mark, by every
// route and with any key, so a function that sees the mark knows the server set it.
func TestNoOutsideCallCarriesTheScheduleHeader(t *testing.T) {
	r := newHandlerRig(t)
	routes := map[string]func(*http.Request){
		"/functions/v1/nightly":              nil,
		"/functions/v1/nightly/sub":          withBearer("service-role-key"),
		"/functions/v1/functions/v1/nightly": nil,
		"/functions/v1/admin/x":              asServiceRole,
		"/studio/proxy/functions/v1/nightly": asStudioAdmin(t),
	}
	for target, auth := range routes {
		before := len(r.worker.seen())
		rec := r.do(http.MethodGet, target, func(req *http.Request) {
			if auth != nil {
				auth(req)
			}
			forgeSchedule(req)
		})
		calls := r.worker.seen()
		if rec.Code != http.StatusOK || len(calls) != before+1 {
			t.Errorf("%s: status = %d, want the call forwarded (%s)", target, rec.Code, rec.Body.String())
			continue
		}
		if marks := scheduleMarks(calls[before].header); len(marks) != 0 {
			t.Errorf("%s: the function was sent %v", target, marks)
		}
	}
}

func TestAWebSocketUpgradeIsRefusedAndUnmarkedToo(t *testing.T) {
	r := newHandlerRig(t)
	upgrade := func(req *http.Request) {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		forgeSchedule(req)
	}
	if rec := r.do(http.MethodGet, "/functions/v1/send-welcome", upgrade); rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	srv := httptest.NewServer(r.handler)
	defer srv.Close()
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/functions/v1/nightly", nil)
	if err != nil {
		t.Fatal(err)
	}
	upgrade(req)
	// The proxy splices an upgrade until the client hangs up, so this one is not kept alive.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	calls := r.worker.seen()
	if len(calls) != 1 {
		t.Fatalf("status = %d, %d calls, want one", resp.StatusCode, len(calls))
	}
	if marks := scheduleMarks(calls[0].header); len(marks) != 0 {
		t.Errorf("the upgrade carried %v", marks)
	}
}

// A custom MCP tool calls its function directly, not through /functions/v1, for an app's user.
func TestAnMCPToolDoesNotCallAQueueHandler(t *testing.T) {
	worker := newFunctionWorker(t)
	m := toolManifest()
	a := newToolRigWith(t, m, worker, nil, withHandlers("summarise-week"))
	rec := a.callTool(t, "summarise_week", `{}`)
	if rec.Code != http.StatusForbidden || len(worker.seen()) != 0 {
		t.Errorf("status = %d, %d calls, want 403 and none (%s)", rec.Code, len(worker.seen()), rec.Body.String())
	}
}
