package sync

import (
	"context"
	"errors"
	"reflect"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/erasure"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

func TestASaveTopicWritesTheRecordAsTheServiceRole(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	got := r.run(t, newEvent("orders/save", orderBody))
	if got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	st := r.db.statements()
	if st[0].sql != "SET LOCAL ROLE service_role" {
		t.Errorf("first statement = %s", st[0].sql)
	}
	if r.db.commits != 1 || r.db.rollback != 1 {
		t.Errorf("commits=%d rollbacks=%d", r.db.commits, r.db.rollback)
	}
	if len(r.caller.calls) != 0 {
		t.Error("a signed tenant must not refetch")
	}
	// The version comes from the record at the declared path, the tenant from the verified event.
	up := r.db.writes()[0]
	if up.args[0] != testTenant || up.args[5] != "2026-12-01T10:00:00Z" {
		t.Errorf("args = %v", up.args)
	}
}

func TestARemoveTopicDeletesByTenantAndID(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	got := r.run(t, newEvent("orders/remove", `{"id":"o-9"}`))
	if got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	w := r.db.writes()
	last := w[len(w)-1]
	if !strings.HasPrefix(last.sql, `DELETE FROM "workspace"."orders"`) || last.args[0] != testTenant || last.args[1] != "o-9" {
		t.Errorf("delete = %+v", last)
	}
}

func TestATopicNothingSubscribesToIsDone(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	if got := r.run(t, newEvent("nothing/here", `{}`)); got.state != store.EventDone {
		t.Errorf("state = %s", got.state)
	}
	if r.db.begun != 0 {
		t.Error("no transaction for an ignored topic")
	}
}

func TestARecordWithAnotherRootIsReadFromTheRoot(t *testing.T) {
	src := orderSource()
	src.Root = "payload.order"
	r := newRig(t, acmeSet(false, src))
	if got := r.run(t, newEvent("orders/save", `{"payload":{"order":`+orderBody+`}}`)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if got := r.run(t, newEvent("orders/save", `{"payload":{}}`)); got.state != store.EventDead || !strings.Contains(got.reason, "root") {
		t.Errorf("state = %s (%s)", got.state, got.reason)
	}
}

func TestVersionCanComeFromTheEnvelopeOrAHeader(t *testing.T) {
	src := orderSource()
	src.Version = &spec.Version{Envelope: "sent_at"}
	r := newRig(t, acmeSet(false, src))
	if got := r.run(t, newEvent("orders/save", `{"id":"o-1","sent_at":"2026-12-02","items":[]}`)); got.state != store.EventDone {
		t.Fatalf("envelope: %s (%s)", got.state, got.reason)
	}
	if v := r.db.writes()[0].args[5]; v != "2026-12-02" {
		t.Errorf("envelope version = %v", v)
	}

	src.Version = &spec.Version{Header: "X-Version"}
	r = newRig(t, acmeSet(false, src))
	ev := newEvent("orders/save", `{"id":"o-1","items":[]}`)
	ev.Headers = map[string]string{"x-version": "7"}
	if got := r.run(t, ev); got.state != store.EventDone {
		t.Fatalf("header: %s (%s)", got.state, got.reason)
	}
	if v := r.db.writes()[0].args[5]; v != "7" {
		t.Errorf("header version = %v", v)
	}
	if got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`)); got.state != store.EventDead || !strings.Contains(got.reason, "version") {
		t.Errorf("a missing version must be given up on: %s (%s)", got.state, got.reason)
	}
}

func TestAnUnsignedTenantSavesTheFetchedRecordNotTheBody(t *testing.T) {
	src := orderSource()
	src.Refetch = &spec.Refetch{Request: spec.RequestSpec{Method: "GET", Path: "/orders/{id}"}, At: "data.order"}
	r := newRig(t, acmeSet(true, src))
	r.caller.reply = jsonReply(200, `{"data":{"order":{"id":"o-1","updated_at":"2026-12-05","total":"REAL","status":"paid"}}}`)

	got := r.run(t, newEvent("orders/save", `{"id":"o-1","updated_at":"2030-01-01","total":"FORGED"}`))
	if got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if len(r.caller.calls) != 1 {
		t.Fatalf("calls = %d", len(r.caller.calls))
	}
	c := r.caller.calls[0]
	if c.integration != "acme" || c.tenant != testTenant || c.vars["id"] != "o-1" || c.req.Path != "/orders/{id}" {
		t.Errorf("refetch call = %+v", c)
	}
	up := r.db.writes()[0]
	joined := ""
	for _, a := range up.args {
		joined += " " + rowText(a)
	}
	if !strings.Contains(joined, "REAL") || strings.Contains(joined, "FORGED") || strings.Contains(joined, "2030") {
		t.Errorf("saved args = %v", up.args)
	}
}

func TestAnUnsignedRefetchReadsItsOwnShape(t *testing.T) {
	src := orderSource()
	src.Refetch = &spec.Refetch{
		Request: spec.RequestSpec{Method: "GET", Path: "/o/{id}"}, At: "",
		Shape: &spec.ShapeSpec{ID: "gid", Version: "modified", Map: map[string]string{"total": "amount", "status": "state"}},
	}
	r := newRig(t, acmeSet(true, src))
	r.caller.reply = jsonReply(200, `{"gid":"o-1","modified":"m1","amount":"5","state":"open"}`)
	if got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	up := r.db.writes()[0]
	if up.args[1] != "o-1" || up.args[3] != "open" || up.args[4] != "5" || up.args[5] != "m1" {
		t.Errorf("args = %v", up.args)
	}
}

func TestARefetchThatSaysNotFoundRemovesTheRecord(t *testing.T) {
	for _, status := range []int{404, 410} {
		src := orderSource()
		src.Refetch = &spec.Refetch{Request: spec.RequestSpec{Method: "GET", Path: "/orders/{id}"}, At: "data.order"}
		r := newRig(t, acmeSet(true, src))
		r.caller.reply = jsonReply(status, `{}`)
		got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`))
		if got.state != store.EventDone {
			t.Fatalf("%d: state = %s (%s)", status, got.state, got.reason)
		}
		w := r.db.writes()
		if last := w[len(w)-1]; !strings.HasPrefix(last.sql, `DELETE FROM "workspace"."orders"`) || last.args[1] != "o-1" {
			t.Errorf("%d: last write = %+v", status, last)
		}
	}
}

func TestANullRecordInTheAnswerCountsAsGone(t *testing.T) {
	src := orderSource()
	src.Refetch = &spec.Refetch{Request: spec.RequestSpec{Method: "POST", Path: "/graphql"}, At: "data.order"}
	r := newRig(t, acmeSet(true, src))
	r.caller.reply = jsonReply(200, `{"data":{"order":null}}`)
	if got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	w := r.db.writes()
	if !strings.HasPrefix(w[len(w)-1].sql, "DELETE") {
		t.Errorf("writes = %+v", w)
	}
}

func TestARefetchFailureLeavesTheEventForRetryAndWritesNothing(t *testing.T) {
	cases := map[string]func(callRecord) (*pacingResponse, error){
		"503": jsonReply(503, `{}`),
		"429": func(callRecord) (*pacingResponse, error) {
			return &pacingResponse{Status: 429, Header: map[string][]string{"Retry-After": {"90"}}}, nil
		},
		"401":        jsonReply(401, `{}`),
		"not json":   jsonReply(200, `<html>`),
		"no path":    jsonReply(200, `{"other":1}`),
		"no key":     func(callRecord) (*pacingResponse, error) { return nil, connections.ErrNoConnection },
		"needs_auth": func(callRecord) (*pacingResponse, error) { return nil, connections.ErrNeedsReauth },
	}
	for name, reply := range cases {
		src := orderSource()
		src.Refetch = &spec.Refetch{Request: spec.RequestSpec{Method: "GET", Path: "/orders/{id}"}, At: "data.order"}
		r := newRig(t, acmeSet(true, src))
		r.caller.reply = reply
		got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`))
		if got.state != store.EventFailed || got.reason == "" || !got.next.After(t0) {
			t.Errorf("%s: state=%s next=%v reason=%q", name, got.state, got.next, got.reason)
		}
		if r.db.begun != 0 {
			t.Errorf("%s: nothing may be written when the refetch fails", name)
		}
	}
}

func TestA429WaitsAtLeastAsLongAsTheServiceAsked(t *testing.T) {
	src := orderSource()
	src.Refetch = &spec.Refetch{Request: spec.RequestSpec{Method: "GET", Path: "/o/{id}"}, At: ""}
	r := newRig(t, acmeSet(true, src))
	r.caller.reply = func(callRecord) (*pacingResponse, error) {
		return &pacingResponse{Status: 429, Header: map[string][]string{"Retry-After": {"90"}}}, nil
	}
	got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`))
	if got.next != t0.Add(90*time.Second) {
		t.Errorf("next = %v, want 90s after the pass", got.next.Sub(t0))
	}
}

func TestAnUnrecoverableRefetchFailureIsGivenUpOnAtOnce(t *testing.T) {
	for name, err := range map[string]error{"removed": connections.ErrRemoved, "not configured": connections.ErrNotConfigured} {
		src := orderSource()
		src.Refetch = &spec.Refetch{Request: spec.RequestSpec{Method: "GET", Path: "/o/{id}"}, At: ""}
		r := newRig(t, acmeSet(true, src))
		r.caller.reply = func(callRecord) (*pacingResponse, error) { return nil, err }
		if got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`)); got.state != store.EventDead {
			t.Errorf("%s: state = %s", name, got.state)
		}
	}
}

func TestAnUnsignedModelWithoutARefetchIsRefused(t *testing.T) {
	r := newRig(t, acmeSet(true, orderSource()))
	got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`))
	if got.state != store.EventDead || !strings.Contains(got.reason, "refetch") {
		t.Errorf("state = %s (%s)", got.state, got.reason)
	}
	src := orderSource()
	src.Refetch = &spec.Refetch{Request: spec.RequestSpec{Method: "GET", Path: "/o/{id}"}}
	r = newRig(t, acmeSet(true, src))
	r.p.cfg.Caller = nil
	if got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`)); got.state != store.EventFailed {
		t.Errorf("no client: state = %s", got.state)
	}
}

func TestAnUnsignedRemoveIsOnlyCarriedOutWhenTheRecordIsGone(t *testing.T) {
	src := orderSource()
	src.Refetch = &spec.Refetch{Request: spec.RequestSpec{Method: "GET", Path: "/o/{id}"}, At: ""}
	r := newRig(t, acmeSet(true, src))
	r.caller.reply = jsonReply(200, `{"id":"o-1"}`)
	if got := r.run(t, newEvent("orders/remove", `{"id":"o-1"}`)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	for _, s := range r.db.writes() {
		if strings.HasPrefix(s.sql, "DELETE") {
			t.Errorf("a record that still exists was deleted on an unsigned say-so: %s", s.sql)
		}
	}
	r.caller.reply = jsonReply(404, ``)
	if got := r.run(t, newEvent("orders/remove", `{"id":"o-1"}`)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	w := r.db.writes()
	if !strings.HasPrefix(w[len(w)-1].sql, "DELETE") {
		t.Errorf("a record the service says is gone must be deleted: %+v", w)
	}
}

func TestAnUnsignedTenantRefusesEveryErasureTopic(t *testing.T) {
	for _, topic := range []string{"people/erase", "account/erase"} {
		r := newRig(t, acmeSet(true, orderSource()))
		got := r.run(t, newEvent(topic, `{"person":{"id":"p-1"}}`))
		if got.state != store.EventDead || !strings.Contains(got.reason, "signature does not cover") {
			t.Errorf("%s: state = %s (%q)", topic, got.state, got.reason)
		}
		if len(r.eraser.calls) != 0 {
			t.Errorf("%s: the eraser ran on an unsigned tenant", topic)
		}
	}
}

func TestASignedErasureTopicCallsTheEraser(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	got := r.run(t, newEvent("people/erase", `{"person":{"id":42}}`))
	if got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if len(r.eraser.calls) != 1 {
		t.Fatalf("calls = %d", len(r.eraser.calls))
	}
	c := r.eraser.calls[0]
	if c.integration != "acme" || c.tenant != testTenant || c.rule.EraseSubject != "person.id" {
		t.Errorf("call = %+v", c)
	}
	if v, _ := spec.Get(c.body, "person.id"); rowText(scalar(v)) != "42" {
		t.Errorf("body = %v", c.body)
	}
}

func TestErasureFailuresAreSortedByKind(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	r.eraser.err = erasure.ErrInvalid
	if got := r.run(t, newEvent("people/erase", `{}`)); got.state != store.EventDead {
		t.Errorf("invalid: state = %s", got.state)
	}
	r.eraser.err = errors.New("database down")
	if got := r.run(t, newEvent("account/erase", `{}`)); got.state != store.EventFailed {
		t.Errorf("failure: state = %s", got.state)
	}
	r.p.cfg.Eraser = nil
	if got := r.run(t, newEvent("account/erase", `{}`)); got.state != store.EventFailed {
		t.Errorf("no eraser: state = %s", got.state)
	}
}

func TestTwoWorkersNeverProcessOneEventTwice(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	for i := 0; i < 60; i++ {
		r.store.add(newEvent("account/erase", `{}`))
	}
	other := NewProcessor(r.p.cfg)
	var wg gosync.WaitGroup
	for _, p := range []*Processor{r.p, other, r.p, other} {
		wg.Add(1)
		go func(p *Processor) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				if _, err := p.RunOnce(context.Background()); err != nil {
					t.Error(err)
				}
			}
		}(p)
	}
	wg.Wait()
	if n := len(r.eraser.calls); n != 60 {
		t.Errorf("60 events were handled %d times", n)
	}
	for _, fe := range r.store.events {
		if fe.state != store.EventDone || fe.ev.Attempts != 1 {
			t.Fatalf("event %d: state=%s attempts=%d", fe.ev.ID, fe.state, fe.ev.Attempts)
		}
	}
}

func TestAnEventIsGivenUpOnAfterEightAttempts(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	r.eraser.err = errors.New("database down")
	fe := r.store.add(newEvent("account/erase", `{}`))
	var delays []time.Duration
	for i := 1; i <= MaxAttempts; i++ {
		r.store.now = fe.next
		r.p.cfg.Now = func() time.Time { return r.store.now }
		if _, err := r.p.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if fe.state == store.EventFailed {
			delays = append(delays, fe.next.Sub(r.store.now))
		}
	}
	if fe.state != store.EventDead || !strings.Contains(fe.reason, "gave up after 8 attempts") {
		t.Fatalf("state = %s (%s)", fe.state, fe.reason)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 64 * time.Second}
	if len(delays) != len(want) {
		t.Fatalf("delays = %v", delays)
	}
	for i := range want {
		if delays[i] != want[i] {
			t.Errorf("delay %d = %v, want %v", i, delays[i], want[i])
		}
	}
}

func TestBackoffIsCappedAtTenMinutes(t *testing.T) {
	if d := delayFor(30, errors.New("x")); d != 10*time.Minute {
		t.Errorf("delay = %v", d)
	}
	if d := delayFor(1, retryAfter(errors.New("x"), "100000")); d != 10*time.Minute {
		t.Errorf("a Retry-After beyond the cap = %v", d)
	}
	if d := delayFor(1, retryAfter(errors.New("x"), "soon")); d != time.Second {
		t.Errorf("an unreadable Retry-After = %v", d)
	}
}

func TestBadDataIsGivenUpOnAndATransientDatabaseFailureIsRetried(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	r.db.exec = func(stmt) (int64, error) {
		return 0, &pgconn.PgError{Code: "23502", Message: "null value in column", Detail: "Failing row contains (SECRET)"}
	}
	got := r.run(t, newEvent("orders/save", orderBody))
	if got.state != store.EventDead || !strings.Contains(got.reason, "23502") || strings.Contains(got.reason, "SECRET") {
		t.Errorf("bad data: %s (%q)", got.state, got.reason)
	}
	r.db.exec = func(stmt) (int64, error) { return 0, &pgconn.PgError{Code: "40001", Message: "serialization"} }
	if got := r.run(t, newEvent("orders/save", orderBody)); got.state != store.EventFailed {
		t.Errorf("serialization: %s", got.state)
	}
}

func TestTransactionFailuresAreRetried(t *testing.T) {
	for name, set := range map[string]func(*fakeDB){
		"begin":  func(d *fakeDB) { d.beginErr = errors.New("no connection") },
		"commit": func(d *fakeDB) { d.commit = errors.New("commit failed") },
		"role":   func(d *fakeDB) { d.roleErr = errors.New("role does not exist") },
	} {
		r := newRig(t, acmeSet(false, orderSource()))
		set(r.db)
		got := r.run(t, newEvent("orders/save", orderBody))
		if got.state != store.EventFailed {
			t.Errorf("%s: state = %s", name, got.state)
		}
	}
}

func TestAnIntegrationMissingFromTheManifestIsRetried(t *testing.T) {
	r := newRig(t, &spec.Set{})
	if got := r.run(t, newEvent("orders/save", `{}`)); got.state != store.EventFailed {
		t.Errorf("state = %s", got.state)
	}
}

func TestABodyThatIsNotJSONIsGivenUpOn(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	if got := r.run(t, newEvent("orders/save", `{`)); got.state != store.EventDead {
		t.Errorf("state = %s", got.state)
	}
}

func TestARecordWithoutAnIDIsGivenUpOn(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	if got := r.run(t, newEvent("orders/save", `{"total":"1"}`)); got.state != store.EventDead {
		t.Errorf("state = %s", got.state)
	}
}

func TestShutdownLeavesAnInFlightEventForItsLeaseToExpire(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	r.store.add(newEvent("account/erase", `{}`))
	ctx, cancel := context.WithCancel(context.Background())
	r.p.cfg.Eraser = cancelingEraser{cancel}
	if _, err := r.p.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if st := r.store.events[0].state; st != store.EventProcessing {
		t.Errorf("a failure during shutdown must not be recorded: %s", st)
	}
	// And a canceled context stops the loop before the second event.
	r.store.add(newEvent("account/erase", `{}`))
	if _, err := r.p.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if st := r.store.events[1].state; st != store.EventProcessing {
		t.Errorf("second event = %s", st)
	}
}

type cancelingEraser struct{ cancel func() }

func (c cancelingEraser) HandleTopic(context.Context, string, spec.ErasureRule, string, any) error {
	c.cancel()
	return context.Canceled
}

func TestStoreFailuresAreSurvived(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	r.store.claimErr = errors.New("db down")
	if _, err := r.p.RunOnce(context.Background()); err == nil {
		t.Error("a claim failure must be reported")
	}
	r.store.claimErr = nil
	r.store.writeErr = errors.New("db down")
	r.store.add(newEvent("account/erase", `{}`))
	if _, err := r.p.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range r.logs.AllEntries() {
		found = found || e.Data["status"] == "unrecorded"
	}
	if !found {
		t.Error("an outcome that could not be stored must be logged")
	}
}

func TestLogsCarryOnlyTheEventFacts(t *testing.T) {
	r := newRig(t, acmeSet(true, orderSource()))
	r.run(t, newEvent("account/erase", `{"person":{"id":"SECRET-BODY"}}`))
	for _, e := range r.logs.AllEntries() {
		for k, v := range e.Data {
			switch k {
			case "integration", "tenant", "topic", "event_id", "status", "component":
			default:
				t.Errorf("unexpected log field %s=%v", k, v)
			}
			if strings.Contains(rowText(v), "SECRET") {
				t.Errorf("a body leaked into the log: %s=%v", k, v)
			}
		}
		if strings.Contains(e.Message, "SECRET") {
			t.Errorf("a body leaked into a log message: %s", e.Message)
		}
	}
}

func TestPurgeRunsOnTheLeaderOnly(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	n, led, err := r.p.Purge(context.Background(), 7*24*time.Hour, 30*24*time.Hour)
	if err != nil || !led || n != 3 {
		t.Fatalf("Purge = %d %v %v", n, led, err)
	}
	if r.store.purged[0] != t0.Add(-7*24*time.Hour) || r.store.purged[1] != t0.Add(-30*24*time.Hour) || r.store.purgeSize != PurgeBatch {
		t.Errorf("purge cutoffs = %v batch %d", r.store.purged, r.store.purgeSize)
	}
	r.store.leader = false
	if n, led, _ := r.p.Purge(context.Background(), 0, 0); led || n != 0 {
		t.Errorf("a replica that is not leader purged %d", n)
	}
}

func TestTheDefaultsFillIn(t *testing.T) {
	p := NewProcessor(Config{})
	if p.cfg.Batch != DefaultBatch || p.cfg.Lease != DefaultLease || p.cfg.Now == nil || p.cfg.Log == nil {
		t.Errorf("cfg = %+v", p.cfg)
	}
}

func TestAFetchedRecordWithoutAnIDAtTheShapesPathIsGivenUpOn(t *testing.T) {
	src := orderSource()
	src.Version, src.Columns.Version = nil, ""
	src.Refetch = &spec.Refetch{
		Request: spec.RequestSpec{Method: "GET", Path: "/o/{id}"},
		Shape:   &spec.ShapeSpec{ID: "gid"},
	}
	r := newRig(t, acmeSet(true, src))
	r.caller.reply = jsonReply(200, `{"other":"o-1"}`)
	if got := r.run(t, newEvent("orders/save", `{"id":"o-1"}`)); got.state != store.EventDead || r.db.begun != 0 {
		t.Errorf("state = %s (%s)", got.state, got.reason)
	}
}

func TestASourceWithNoVersionIsSavedWithoutOne(t *testing.T) {
	src := orderSource()
	src.Version, src.Columns.Version = nil, ""
	r := newRig(t, acmeSet(false, src))
	if got := r.run(t, newEvent("orders/save", orderBody)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if strings.Contains(r.db.writes()[0].sql, "WHERE") {
		t.Errorf("a guard without a version: %s", r.db.writes()[0].sql)
	}
}

func TestALongFailureReasonIsCut(t *testing.T) {
	if got := reasonOf(errors.New(strings.Repeat("x", 2000))); len(got) != maxReason {
		t.Errorf("len = %d", len(got))
	}
}

func TestPlanRefusesAnObjectThatIsNull(t *testing.T) {
	src := orderSource()
	src.Root = "order"
	r := newRig(t, acmeSet(false, src))
	if got := r.run(t, newEvent("orders/save", `{"order":null}`)); got.state != store.EventDead {
		t.Errorf("state = %s", got.state)
	}
}

func TestTwoSourcesOnOneTopicAreWrittenInOneTransaction(t *testing.T) {
	set := acmeSet(false, orderSource())
	second := orderSource()
	second.Save, second.Remove, second.Children = []string{"orders/save"}, nil, nil
	set.Sources["audit"] = second
	r := newRig(t, set)
	if got := r.run(t, newEvent("orders/save", orderBody)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if r.db.begun != 1 || r.db.commits != 1 {
		t.Errorf("begun=%d commits=%d", r.db.begun, r.db.commits)
	}
	if !strings.Contains(r.db.writes()[0].sql, `"audit"`) {
		t.Errorf("tables are written in name order: %s", r.db.writes()[0].sql)
	}
}

func TestAnUnsignedRefetchSavesTheChildrenItsOwnShapePlaces(t *testing.T) {
	src := orderSource()
	src.Refetch = &spec.Refetch{
		Request: spec.RequestSpec{Method: "GET", Path: "/o/{id}"}, At: "",
		Shape: &spec.ShapeSpec{
			ID: "gid", Version: "modified", Map: map[string]string{"total": "amount", "status": "state"},
			Children: map[string]spec.ShapeChild{"order_items": {Path: "lines.nodes", ID: "gid|tail", Map: map[string]string{"sku": "code"}}},
		},
	}
	r := newRig(t, acmeSet(true, src))
	r.caller.reply = jsonReply(200, `{"gid":"o-1","modified":"m1","amount":"5","state":"open",
		"lines":{"nodes":[{"gid":"gid://example/Line/7","code":"A"},{"gid":"gid://example/Line/8","code":"B"}]}}`)
	if got := r.run(t, newEvent("orders/save", `{"id":"o-1","items":[{"id":"stale","sku":"Z"}]}`)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	var kids []stmt
	for _, w := range r.db.writes() {
		if strings.HasPrefix(w.sql, `INSERT INTO "workspace"."order_items"`) {
			kids = append(kids, w)
		}
	}
	if len(kids) != 2 || kids[0].args[1] != "7" || kids[0].args[3] != "A" || kids[1].args[1] != "8" || kids[1].args[3] != "B" {
		t.Fatalf("child inserts = %+v", kids)
	}
	if kids[0].args[2] != "o-1" {
		t.Errorf("a child must point at the refetched record: %v", kids[0].args)
	}
}

func TestAShapeChangesOnlyTheChildrenItLists(t *testing.T) {
	src := orderSource()
	src.Children = append(src.Children, spec.Child{
		Path: "notes", Table: "order_notes", ParentColumn: "order_id", ID: "id",
		Columns: spec.ChildColumns{ID: "external_id"}, Map: map[string]string{"text": "text"},
	})
	sh := &spec.ShapeSpec{Children: map[string]spec.ShapeChild{
		"order_items": {Path: "lines", ID: "gid", Map: map[string]string{"sku": "code"}},
	}}
	got := shapedBy(src, sh).Children
	if want := (spec.Child{Path: "lines", Table: "order_items", ParentColumn: "order_id", ID: "gid",
		Columns: src.Children[0].Columns, Map: map[string]string{"sku": "code"}}); !reflect.DeepEqual(got[0], want) {
		t.Errorf("listed child = %+v, want %+v", got[0], want)
	}
	if !reflect.DeepEqual(got[1], src.Children[1]) {
		t.Errorf("an unlisted child changed: %+v", got[1])
	}
	if src.Children[0].Path != "items" || src.Children[0].ID != "id" {
		t.Errorf("shaping changed the source's own children: %+v", src.Children[0])
	}
}

func TestAShapeChildWithOnlyAPathKeepsTheChildsIDAndMap(t *testing.T) {
	src := orderSource()
	sh := &spec.ShapeSpec{Children: map[string]spec.ShapeChild{"order_items": {Path: "lines"}}}
	got := shapedBy(src, sh).Children[0]
	if got.Path != "lines" || got.ID != "id" || !reflect.DeepEqual(got.Map, src.Children[0].Map) {
		t.Errorf("child = %+v", got)
	}
}
