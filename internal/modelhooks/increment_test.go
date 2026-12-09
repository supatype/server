package modelhooks

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	incPath = "/rpc/increment"
	incBody = `{"model_table":"posts","record_id":"p1","deltas":{"views":5,"likes":-1},"returning":true}`
)

func afterHooks() map[string]TableHooksView {
	return map[string]TableHooksView{"posts": {EventAfterChange: HookConfigEntry{Function: "notify"}}}
}

func TestIncrementIsRecognisedOnlyAsAPostWithTheSupatypeProfile(t *testing.T) {
	req := func(method, profile, path string) *http.Request {
		r, _ := http.NewRequest(method, "http://x"+path, nil)
		if profile != "" {
			r.Header.Set("Content-Profile", profile)
		}
		return r
	}
	if kind, ok := lifecycleCall(req(http.MethodPost, "supatype", incPath)); !ok || kind != kindIncrement {
		t.Fatalf("POST with the supatype profile = %v %v, want an increment", kind, ok)
	}
	for name, r := range map[string]*http.Request{
		"GET":           req(http.MethodGet, "supatype", incPath),
		"other profile": req(http.MethodPost, "public", incPath),
		"no profile":    req(http.MethodPost, "", incPath),
		"other path":    req(http.MethodPost, "supatype", "/rpc/incremental"),
	} {
		if _, ok := lifecycleCall(r); ok {
			t.Errorf("%s was taken for an increment", name)
		}
	}
	if got := viaOf(kindIncrement); got != "rpc/increment" {
		t.Fatalf("via = %q", got)
	}
}

func TestIncrementOfAModelWithABeforeHookIsRefusedAndNeverReachesTheDatabase(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
	status, msg := s.publish(t, incPath, "supatype", incBody)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d %q, want 422", status, msg)
	}
	if !strings.Contains(msg, `"message"`) || !strings.Contains(msg, "before-change hook") || !strings.Contains(msg, "ordinary update") {
		t.Fatalf("message does not say why or what to do: %q", msg)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("a refused increment still reached the database")
	}
	if events, _ := s.hooks(); len(events) != 0 {
		t.Fatalf("a hook ran for a refused increment: %v", events)
	}
}

func TestIncrementRefusesAValidatorOnACountedColumnOnly(t *testing.T) {
	counted := map[string]TableValidatorsView{"posts": {"likes": HookConfigEntry{Function: "check_likes"}}}
	s := newPublishStack(t, publishOpts{validators: counted})
	status, msg := s.publish(t, incPath, "supatype", incBody)
	if status != http.StatusUnprocessableEntity || !strings.Contains(msg, "likes") || !strings.Contains(msg, "validator") {
		t.Fatalf("got %d %q, want a 422 naming the validated column", status, msg)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("a refused increment still reached the database")
	}

	other := newPublishStack(t, publishOpts{validators: checkedValidators()})
	status, _ = other.publish(t, incPath, "supatype", incBody)
	if status != http.StatusOK {
		t.Fatalf("a validator on another column: status = %d, want the call passed through", status)
	}
	if calls, body := other.upstream(); calls != 1 || body != incBody {
		t.Fatalf("upstream calls=%d body=%q", calls, body)
	}
	if events, _ := other.hooks(); len(events) != 0 {
		t.Fatalf("a validator on an uncounted column ran: %v", events)
	}
}

func TestIncrementOfAPlainModelPassesThroughWithTheBodyIntact(t *testing.T) {
	cases := map[string]publishOpts{
		"no hooks at all":      {},
		"other model's hooks":  {hooks: map[string]TableHooksView{"comments": beforeHooks("m")["posts"]}},
		"after hook only":      {hooks: afterHooks()},
		"other model's before": {hooks: map[string]TableHooksView{"comments": beforeHooks("m")["posts"]}, validators: map[string]TableValidatorsView{"comments": {"views": HookConfigEntry{Function: "v"}}}},
	}
	for name, o := range cases {
		t.Run(name, func(t *testing.T) {
			s := newPublishStack(t, o)
			status, _ := s.publish(t, incPath, "supatype", incBody)
			if status != http.StatusOK {
				t.Fatalf("status = %d, want the call passed through", status)
			}
			if calls, body := s.upstream(); calls != 1 || body != incBody {
				t.Fatalf("upstream calls=%d body=%q, want the untouched body once", calls, body)
			}
		})
	}
}

func TestIncrementOtherProfilesAreLeftAlone(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
	if status, _ := s.publish(t, incPath, "public", incBody); status != http.StatusOK {
		t.Fatalf("status = %d, want a function of another schema left alone", status)
	}
}

func TestIncrementRunsTheAfterHookOnceAsAnUpdateAndOnlyOnSuccess(t *testing.T) {
	cb := NewCallback(CallbackOptions{PrimaryKey: func(*http.Request, string) []string { return []string{"id"} }})
	ok := newPublishStack(t, publishOpts{hooks: afterHooks(), callback: cb})
	if status, _ := ok.publish(t, incPath, "supatype", incBody); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	ok.waitForHooks(t, 1)
	time.Sleep(100 * time.Millisecond)
	events, payloads := ok.hooks()
	if len(events) != 1 || events[0] != EventAfterChange {
		t.Fatalf("events = %v, want exactly one afterChange", events)
	}
	p := payloads[0]
	if string(p["table"]) != `"posts"` || string(p["operation"]) != `"update"` || string(p["filter"]) != `"id=eq.p1"` {
		t.Fatalf("payload table/operation/filter = %s %s %s", p["table"], p["operation"], p["filter"])
	}

	failed := newPublishStack(t, publishOpts{hooks: afterHooks(), upstream: http.StatusForbidden})
	if status, _ := failed.publish(t, incPath, "supatype", incBody); status != http.StatusForbidden {
		t.Fatalf("status = %d", status)
	}
	time.Sleep(100 * time.Millisecond)
	if events, _ := failed.hooks(); len(events) != 0 {
		t.Fatalf("after hook fired for an increment that failed: %v", events)
	}
}

func TestIncrementThatCannotBeReadHerePassesToTheFunction(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":         `not json`,
		"null":             `null`,
		"no model_table":   `{"record_id":"p1","deltas":{"views":1}}`,
		"a non-text table": `{"model_table":{"a":1},"deltas":{"views":1}}`,
		"deltas an array":  `{"model_table":"posts","record_id":"p1","deltas":[1]}`,
		"no deltas":        `{"model_table":"posts","record_id":"p1"}`,
	} {
		s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
		if status, _ := s.publish(t, incPath, "supatype", body); status != http.StatusOK {
			t.Errorf("%s: status = %d, want the call passed to the function", name, status)
		}
		if n, got := s.upstream(); n != 1 || got != body {
			t.Errorf("%s: upstream calls=%d body=%q, want the untouched body", name, n, got)
		}
	}
}
