package sync

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/integrations/store"
)

const replayKey = "service-role-key-for-tests-only-0123456789"

// fakeReplayer is the events table as replay sees it: it requeues what the filter picks.
type fakeReplayer struct {
	store *fakeStore
	got   store.ReplayFilter
	err   error
}

func (f *fakeReplayer) ReplayEvents(_ context.Context, flt store.ReplayFilter) (int64, error) {
	f.got = flt
	if f.err != nil {
		return 0, f.err
	}
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	var n int64
	for _, fe := range f.store.events {
		byID := false
		for _, id := range flt.IDs {
			byID = byID || id == fe.ev.ID
		}
		byState := flt.Integration != "" && fe.ev.Integration == flt.Integration && fe.state == flt.State
		if (byID && fe.state != store.EventPending && fe.state != store.EventProcessing) || byState {
			fe.state, fe.ev.Attempts, fe.next, fe.reason = store.EventPending, 0, t0, ""
			n++
		}
	}
	return n, nil
}

func postReplay(h http.Handler, body string, authed bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/integrations/v1/events/replay", strings.NewReader(body))
	if authed {
		req.Header.Set("Authorization", "Bearer "+replayKey)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestReplayRequeuesAFailedEvent(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	r.eraser.err = errors.New("down")
	fe := r.store.add(newEvent("account/erase", `{}`))
	for i := 0; i < MaxAttempts; i++ {
		r.store.now = fe.next
		r.p.cfg.Now = func() time.Time { return r.store.now }
		if _, err := r.p.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if fe.state != store.EventDead {
		t.Fatalf("setup: state = %s", fe.state)
	}

	h := ReplayHandler(&fakeReplayer{store: r.store}, func() string { return replayKey })
	rec := postReplay(h, `{"ids":[`+itoa(fe.ev.ID)+`]}`, true)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"replayed":1}` {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
	if fe.state != store.EventPending || fe.ev.Attempts != 0 || fe.reason != "" {
		t.Errorf("event = %+v", fe)
	}
	// The worker now processes it again.
	r.eraser.err = nil
	if _, err := r.p.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fe.state != store.EventDone {
		t.Errorf("after replay: %s", fe.state)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestReplayByIntegrationAndState(t *testing.T) {
	st := newFakeStore()
	a := st.add(newEvent("x", `{}`))
	a.state = store.EventDead
	b := st.add(newEvent("x", `{}`))
	b.state = store.EventDone
	rp := &fakeReplayer{store: st}
	rec := postReplay(ReplayHandler(rp, func() string { return replayKey }), `{"integration":"acme","state":"dead"}`, true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"replayed":1`) {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
	if a.state != store.EventPending || b.state != store.EventDone || rp.got.State != "dead" || rp.got.Integration != "acme" {
		t.Errorf("a=%s b=%s filter=%+v", a.state, b.state, rp.got)
	}
}

func TestReplayNeedsTheServiceRole(t *testing.T) {
	h := ReplayHandler(&fakeReplayer{store: newFakeStore()}, func() string { return replayKey })
	if rec := postReplay(h, `{"ids":[1]}`, false); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "service_role_required") {
		t.Errorf("answer = %d %s", rec.Code, rec.Body.String())
	}
	// A server with no service key configured admits nobody, not even an empty bearer.
	h = ReplayHandler(&fakeReplayer{store: newFakeStore()}, nil)
	if rec := postReplay(h, `{"ids":[1]}`, true); rec.Code != http.StatusUnauthorized {
		t.Errorf("answer = %d", rec.Code)
	}
}

func TestReplayRefusesABadRequest(t *testing.T) {
	h := ReplayHandler(&fakeReplayer{store: newFakeStore()}, func() string { return replayKey })
	for name, body := range map[string]string{
		"not json":     `[`,
		"unknown":      `{"id":1}`,
		"empty":        `{}`,
		"both":         `{"ids":[1],"integration":"acme","state":"dead"}`,
		"no state":     `{"integration":"acme"}`,
		"bad state":    `{"integration":"acme","state":"done"}`,
		"too many ids": `{"ids":[` + strings.Repeat("1,", maxReplayIDs) + `1]}`,
	} {
		rec := postReplay(h, body, true)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") {
			t.Errorf("%s: answer = %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

func TestAReplayFailureAnswers500WithoutTheCause(t *testing.T) {
	h := ReplayHandler(&fakeReplayer{store: newFakeStore(), err: errors.New("password=hunter2")}, func() string { return replayKey })
	rec := postReplay(h, `{"ids":[1]}`, true)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "hunter2") {
		t.Errorf("answer = %d %s", rec.Code, rec.Body.String())
	}
}
