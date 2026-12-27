package schedules

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/proxy"
)

func TestRunWorksQueuesBesideTheTimedJobsAndStopsBoth(t *testing.T) {
	store := newFakeQueues(queueNamed("email"))
	store.put("email", "0:1")
	fns := &fakeFunctions{result: Result{Outcome: OutcomeOK}, answer: map[string]string{"email-fn": `{"ack":["0:1"]}`}}
	runs := &fakeRunStore{}
	svc := New(Deps{
		Manifest: func() *proxy.RouteManifest { return nil },
		Leader:   &fakeLeader{lease: &fakeLease{alive: true}},
		Invoker:  &fakeInvoker{},
		Runs:     runs,
		Tick:     time.Millisecond,
		Queues:   QueueDeps{Store: store, Invoker: fns, Poll: time.Millisecond},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { svc.Run(ctx); close(done) }()
	eventually(t, "the message was settled", func() (ok bool) {
		store.set(func() { ok = len(store.settles) == 1 })
		return
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// Studio encodes a job name as it encodes any path segment, and a queue's holds a colon.
func TestAQueueJobsHistoryIsReadByItsEncodedName(t *testing.T) {
	svc := New(Deps{})
	store := &fakeRunStore{runs: []RunRecord{{JobName: "queue:email", Detail: &RunDetail{IDs: []string{"0:1"}, Acked: 1}}}}
	svc.setRunStore(store)
	for _, target := range []string{"/queue:email/runs", "/queue%3Aemail/runs"} {
		code, body := serve(t, svc, http.MethodGet, target)
		if code != http.StatusOK || store.lastJob != "queue:email" {
			t.Errorf("GET %s = %d, job %q", target, code, store.lastJob)
		}
		if !strings.Contains(body, `"detail":{"ids":["0:1"],"acked":1,"retried":0,"dead":0}`) {
			t.Errorf("body = %s", body)
		}
	}
}
