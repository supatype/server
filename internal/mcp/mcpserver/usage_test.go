package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

// controlPlane records usage posts and answers with status.
type controlPlane struct {
	mu      sync.Mutex
	status  int
	auth    []string
	batches []usageBatch
}

func newControlPlane(t *testing.T) (*controlPlane, *httptest.Server) {
	t.Helper()
	cp := &controlPlane{status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var batch usageBatch
		if err := json.Unmarshal(b, &batch); err != nil {
			t.Errorf("body %s: %v", b, err)
		}
		cp.mu.Lock()
		defer cp.mu.Unlock()
		cp.auth = append(cp.auth, r.Header.Get("Authorization"))
		cp.batches = append(cp.batches, batch)
		w.WriteHeader(cp.status)
	}))
	t.Cleanup(srv.Close)
	return cp, srv
}

func (cp *controlPlane) setStatus(s int) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	cp.status = s
}

func quietLog() logrus.FieldLogger {
	log, _ := test.NewNullLogger()
	return log
}

func TestUsageReporterPostsCountsPerTenant(t *testing.T) {
	cp, srv := newControlPlane(t)
	u := NewUsageReporter(srv.URL, "usage-token", quietLog())
	u.Count(testTenant)
	u.Count(otherTenant)
	u.Count(testTenant)
	if err := u.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cp.batches) != 1 || cp.auth[0] != "Bearer usage-token" {
		t.Fatalf("posts = %+v auth %v", cp.batches, cp.auth)
	}
	b := cp.batches[0]
	if _, err := uuid.FromString(b.BatchID); err != nil {
		t.Fatalf("batch_id %q is not a uuid", b.BatchID)
	}
	want := []usageCount{{Tenant: "proj1", Surface: "studio", Calls: 2}, {Tenant: "proj2", Surface: "studio", Calls: 1}}
	if len(b.Counts) != 2 || b.Counts[0] != want[0] || b.Counts[1] != want[1] {
		t.Fatalf("counts = %+v, want %+v", b.Counts, want)
	}
	if err := u.Flush(context.Background()); err != nil || len(cp.batches) != 1 {
		t.Fatalf("nothing new was counted, so nothing may be posted: %d posts, %v", len(cp.batches), err)
	}
}

func TestUsageReporterRetriesAFailedBatchUnchanged(t *testing.T) {
	cp, srv := newControlPlane(t)
	cp.setStatus(http.StatusInternalServerError)
	u := NewUsageReporter(srv.URL, "tok", quietLog())
	u.Count(testTenant)
	if err := u.Flush(context.Background()); err == nil {
		t.Fatal("a refused post must be an error")
	}
	u.Count(testTenant)
	u.Count(otherTenant)
	cp.setStatus(http.StatusOK)
	if err := u.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cp.batches) != 3 {
		t.Fatalf("posts = %+v, want the failed batch, its retry and then the new counts", cp.batches)
	}
	first, retry, next := cp.batches[0], cp.batches[1], cp.batches[2]
	if retry.BatchID != first.BatchID || len(retry.Counts) != 1 || retry.Counts[0].Calls != 1 {
		t.Fatalf("retry = %+v, want the first batch unchanged %+v", retry, first)
	}
	if next.BatchID == first.BatchID || len(next.Counts) != 2 {
		t.Fatalf("next = %+v, want a fresh batch of the later counts", next)
	}
}

func TestUsageReporterMemoryStaysBounded(t *testing.T) {
	cp, srv := newControlPlane(t)
	cp.setStatus(http.StatusServiceUnavailable)
	u := NewUsageReporter(srv.URL, "tok", quietLog())
	for i := 0; i < 50; i++ {
		u.Count(testTenant)
		_ = u.Flush(context.Background())
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.counts) != 1 || u.counts[usageKey{tenant: testTenant, surface: SurfaceStudio}] != 49 || u.pending == nil || u.pending.Counts[0].Calls != 1 {
		t.Fatalf("counts %v pending %+v: want one waiting batch and one number per tenant", u.counts, u.pending)
	}
}

func TestUsageReporterWithoutURLOnlyLogs(t *testing.T) {
	log, hook := test.NewNullLogger()
	u := NewUsageReporter("", "", log)
	u.Count(testTenant)
	if err := u.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hook.Entries) != 1 {
		t.Fatalf("log entries = %d, want 1", len(hook.Entries))
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.counts) != 0 || u.pending != nil {
		t.Fatal("logged counts must be cleared")
	}
}

func TestUsageReporterRunFlushesOnEachTick(t *testing.T) {
	cp, srv := newControlPlane(t)
	u := NewUsageReporter(srv.URL, "tok", quietLog())
	u.Count(testTenant)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); u.Run(ctx, 10*time.Millisecond) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		cp.mu.Lock()
		n := len(cp.batches)
		cp.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run never flushed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}
