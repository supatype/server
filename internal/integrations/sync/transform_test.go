package sync

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/modelhooks"
)

func transformRig(t *testing.T, reply func(string) (HookAnswer, error)) *rig {
	t.Helper()
	src := orderSource()
	src.Transform = "shape-order"
	r := newRig(t, acmeSet(false, src))
	r.hooks.reply = reply
	return r
}

func TestATransformThatSaysNothingKeepsTheMappedRow(t *testing.T) {
	r := transformRig(t, nil)
	if got := r.run(t, newEvent("orders/save", orderBody)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if len(r.hooks.calls) != 1 || len(r.db.writes()) != 4 {
		t.Errorf("hook calls = %d, writes = %d", len(r.hooks.calls), len(r.db.writes()))
	}
	p := r.hooks.calls[0]
	if p.function != "shape-order" || p.payload["table"] != "orders" || p.payload["tenant"] != testTenant ||
		p.payload["topic"] != "orders/save" || p.payload["eventId"] == "" {
		t.Errorf("payload = %v", p.payload)
	}
	if obj, _ := p.payload["object"].(map[string]any); obj["id"] != "o-1" {
		t.Errorf("the hook must see the record: %v", p.payload["object"])
	}
}

func TestATransformReturnsTheRowsToSave(t *testing.T) {
	r := transformRig(t, func(string) (HookAnswer, error) {
		return HookAnswer{Rows: []byte(`[{"total":"9"},{"external_id":"o-2","total":3}]`)}, nil
	})
	if got := r.run(t, newEvent("orders/save", orderBody)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	w := r.db.writes()
	if len(w) != 5 {
		t.Fatalf("want two rows and the first one's children, got %d statements", len(w))
	}
	if w[0].args[4] != "9" || w[0].args[1] != "o-1" {
		t.Errorf("first row = %v", w[0].args)
	}
	last := w[4]
	if last.args[1] != "o-2" || last.args[4] != "3" || last.args[0] != testTenant {
		t.Errorf("second row = %v", last.args)
	}
}

func TestATransformThatReturnsNoRowsSavesNothing(t *testing.T) {
	r := transformRig(t, func(string) (HookAnswer, error) { return HookAnswer{Rows: []byte(`[]`)}, nil })
	if got := r.run(t, newEvent("orders/save", orderBody)); got.state != store.EventDone {
		t.Fatalf("state = %s (%s)", got.state, got.reason)
	}
	if n := len(r.db.writes()); n != 0 {
		t.Errorf("writes = %d", n)
	}
	r = transformRig(t, func(string) (HookAnswer, error) { return HookAnswer{Rows: []byte(` null `)}, nil })
	r.run(t, newEvent("orders/save", orderBody))
	if n := len(r.db.writes()); n != 4 {
		t.Errorf("a null answer means carry on: writes = %d", n)
	}
}

func TestATransformCannotNameAnUnknownColumnOrTheTenant(t *testing.T) {
	for name, rows := range map[string]string{
		"unknown": `[{"password":"x"}]`,
		"tenant":  `[{"account":"someone-else"}]`,
		"shape":   `{"not":"a list"}`,
	} {
		r := transformRig(t, func(string) (HookAnswer, error) { return HookAnswer{Rows: []byte(rows)}, nil })
		got := r.run(t, newEvent("orders/save", orderBody))
		if got.state != store.EventDead || r.db.begun != 0 {
			t.Errorf("%s: state = %s, transactions = %d (%s)", name, got.state, r.db.begun, got.reason)
		}
	}
}

func TestAHookThatRejectsIsFinalAndOneThatIsDownIsRetried(t *testing.T) {
	r := transformRig(t, func(string) (HookAnswer, error) { return HookAnswer{}, ErrHookRejected })
	if got := r.run(t, newEvent("orders/save", orderBody)); got.state != store.EventDead {
		t.Errorf("rejected: %s", got.state)
	}
	r = transformRig(t, func(string) (HookAnswer, error) { return HookAnswer{}, errors.New("did not answer") })
	if got := r.run(t, newEvent("orders/save", orderBody)); got.state != store.EventFailed {
		t.Errorf("down: %s", got.state)
	}
	r = transformRig(t, nil)
	r.p.cfg.Hooks = nil
	if got := r.run(t, newEvent("orders/save", orderBody)); got.state != store.EventFailed {
		t.Errorf("no runner: %s", got.state)
	}
}

func TestATopicWithAHandlerGoesToTheHookNotTheMapping(t *testing.T) {
	r := newRig(t, acmeSet(false, orderSource()))
	got := r.run(t, newEvent("orders/hooked", `{"id":"o-1"}`))
	if got.state != store.EventDone || len(r.hooks.calls) != 1 || r.hooks.calls[0].function != "on-order" {
		t.Fatalf("state = %s, calls = %+v", got.state, r.hooks.calls)
	}
	if r.db.begun != 0 {
		t.Error("a handled topic writes nothing itself")
	}
	r.hooks.reply = func(string) (HookAnswer, error) { return HookAnswer{}, errors.New("down") }
	if got := r.run(t, newEvent("orders/hooked", `{}`)); got.state != store.EventFailed {
		t.Errorf("a failing handler is retried: %s", got.state)
	}
}

func TestTheDispatcherCallerReadsTheHooksVerdict(t *testing.T) {
	var gotBody string
	status, answer := 204, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	caller := DispatcherCaller{
		Dispatcher: modelhooks.NewDispatcher(srv.Client(), ""),
		Resolve:    func(fn string) (string, error) { return srv.URL + "/hooks/" + fn, nil },
	}
	ctx := context.Background()

	if ans, err := caller.Call(ctx, "f", []byte(`{"a":1}`)); err != nil || len(ans.Rows) != 0 || gotBody != `{"a":1}` {
		t.Errorf("proceed: %+v %v body=%q", ans, err, gotBody)
	}
	status, answer = 200, `{"rows":[{"total":"1"}]}`
	if ans, err := caller.Call(ctx, "f", nil); err != nil || string(ans.Rows) != `[{"total":"1"}]` {
		t.Errorf("replace: %+v %v", ans, err)
	}
	status, answer = 422, `no`
	if _, err := caller.Call(ctx, "f", nil); !errors.Is(err, ErrHookRejected) {
		t.Errorf("reject: %v", err)
	}
	status = 500
	if _, err := caller.Call(ctx, "f", nil); err == nil || errors.Is(err, ErrHookRejected) {
		t.Errorf("unavailable: %v", err)
	}
	caller.Resolve = func(string) (string, error) { return "", errors.New("no such hook") }
	if _, err := caller.Call(ctx, "f", nil); err == nil || !strings.Contains(err.Error(), "cannot be reached") {
		t.Errorf("resolve: %v", err)
	}
	caller.TimeoutMs = 50
	caller.Resolve = func(fn string) (string, error) { return srv.URL, nil }
	status = 204
	if _, err := caller.Call(ctx, "f", nil); err != nil {
		t.Errorf("explicit timeout: %v", err)
	}
}
