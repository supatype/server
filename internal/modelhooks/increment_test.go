package modelhooks

import (
	"io"
	"net/http"
	"strings"
	"testing"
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
	for _, path := range []string{incPath + "/", "/" + incPath, incPath + "//", "/rpc//increment", "/rpc/./increment"} {
		if kind, ok := lifecycleCall(req(http.MethodPost, "supatype", path)); !ok || kind != kindIncrement {
			t.Errorf("%q = %v %v, want an increment", path, kind, ok)
		}
	}
	if kind, ok := lifecycleCall(req(http.MethodPost, " Supatype ", incPath)); !ok || kind != kindIncrement {
		t.Errorf("a differently cased profile = %v %v, want an increment", kind, ok)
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
	// Closing the server waits for every request it is serving to finish, so what is counted next is
	// everything the call will ever send, not what had arrived by some moment.
	ok.server.Close()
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
	failed.server.Close()
	if events, _ := failed.hooks(); len(events) != 0 {
		t.Fatalf("after hook fired for an increment that failed: %v", events)
	}
}

// incrementSent is one increment call with the headers a test varies.
type incrementSent struct {
	contentType string
	prefer      string
	body        string
}

func (s *publishStack) sendIncrement(t *testing.T, in incrementSent) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.server.URL+incPath, strings.NewReader(in.body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Profile", "supatype")
	req.Header.Set("Authorization", "Bearer caller-token")
	if in.contentType != "" {
		req.Header.Set("Content-Type", in.contentType)
	}
	if in.prefer != "" {
		req.Header.Set("Prefer", in.prefer)
	}
	res, err := s.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(out)
}

const jsonType = "application/json"

// unreadableIncrements are calls the gate cannot read, or that PostgREST could read some other way.
var unreadableIncrements = map[string]incrementSent{
	"not JSON":             {jsonType, "", `not json`},
	"null":                 {jsonType, "", `null`},
	"an array":             {jsonType, "", `[{"model_table":"posts","record_id":"p1","deltas":{"likes":1}}]`},
	"a form":               {"application/x-www-form-urlencoded", "", `model_table=posts&record_id=p1&deltas={"likes":1}`},
	"a form sent as JSON":  {jsonType, "", `model_table=posts&record_id=p1`},
	"text":                 {"text/plain", "", incBody},
	"csv":                  {"text/csv", "", `model_table,record_id`},
	"deltas a string":      {jsonType, "", `{"model_table":"posts","record_id":"p1","deltas":"{\"likes\":1}"}`},
	"deltas an array":      {jsonType, "", `{"model_table":"posts","record_id":"p1","deltas":[1]}`},
	"no deltas":            {jsonType, "", `{"model_table":"posts","record_id":"p1"}`},
	"no model_table":       {jsonType, "", `{"record_id":"p1","deltas":{"views":1}}`},
	"a non-text table":     {jsonType, "", `{"model_table":{"a":1},"deltas":{"views":1}}`},
	"params single-object": {jsonType, "params=single-object", incBody},
	"params multiple":      {jsonType, "return=minimal, Params=multiple-objects", incBody},
}

// badDeltas are the unreadable calls whose model_table reads, so a before hook is answered first.
var badDeltas = map[string]bool{"deltas a string": true, "deltas an array": true, "no deltas": true}

func TestIncrementTheGateCannotReadIsRefusedWhenTheProjectDeclaresHooks(t *testing.T) {
	projects := map[string]publishOpts{
		"a before hook":    {hooks: beforeHooks("moderate")},
		"an after hook":    {hooks: afterHooks()},
		"a validator only": {validators: checkedValidators()},
	}
	for project, o := range projects {
		for name, in := range unreadableIncrements {
			s := newPublishStack(t, o)
			status, msg := s.sendIncrement(t, in)
			want := http.StatusBadRequest
			if project == "a before hook" && badDeltas[name] {
				want = http.StatusUnprocessableEntity // the before hook is decided as soon as model_table reads
			}
			if status != want || !strings.Contains(msg, `"message"`) {
				t.Errorf("%s, %s: got %d %q, want a %d with a message", project, name, status, msg, want)
			}
			if calls, _ := s.upstream(); calls != 0 {
				t.Errorf("%s, %s: a call the gate could not read was forwarded", project, name)
			}
		}
	}
}

func TestIncrementTheGateCannotReadPassesUntouchedWhenTheProjectDeclaresNothing(t *testing.T) {
	for name, in := range unreadableIncrements {
		s := newPublishStack(t, publishOpts{})
		if status, _ := s.sendIncrement(t, in); status != http.StatusOK {
			t.Errorf("%s: status = %d, want the call passed to the function", name, status)
		}
		if n, got := s.upstream(); n != 1 || got != in.body {
			t.Errorf("%s: upstream calls=%d body=%q, want the untouched body", name, n, got)
		}
	}
}

func TestIncrementBeforeHookRefusalDoesNotWaitForTheDeltas(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
	status, msg := s.sendIncrement(t, incrementSent{jsonType, "", `{"model_table":"posts","deltas":"nope"}`})
	if status != http.StatusUnprocessableEntity || !strings.Contains(msg, "before-change hook") {
		t.Fatalf("got %d %q, want the before-hook 422 once model_table reads", status, msg)
	}
}

func TestIncrementWithAJSONContentTypeOfAnyFormIsRead(t *testing.T) {
	for _, contentType := range []string{"application/json; charset=utf-8", "Application/JSON", ""} {
		s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
		if status, _ := s.sendIncrement(t, incrementSent{contentType, "", incBody}); status != http.StatusUnprocessableEntity {
			t.Errorf("content type %q: status = %d, want the body read and the 422 given", contentType, status)
		}
	}
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
	if status, _ := s.sendIncrement(t, incrementSent{jsonType, "return=representation", incBody}); status != http.StatusUnprocessableEntity {
		t.Errorf("an ordinary Prefer: status = %d, want the body read and the 422 given", status)
	}
}

func TestIncrementWithADifferentlyCasedProfileIsGatedLikeTheExactOne(t *testing.T) {
	for _, profile := range []string{"Supatype", "SUPATYPE", " supatype "} {
		s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
		if status, _ := s.publish(t, incPath, profile, incBody); status != http.StatusUnprocessableEntity {
			t.Errorf("profile %q: status = %d, want 422", profile, status)
		}
		if calls, _ := s.upstream(); calls != 0 {
			t.Errorf("profile %q: a refused increment reached the database", profile)
		}
	}
}

// Without a record_id the function has nothing to update and refuses the call itself; if it answered
// success all the same, the after hook is told an update whose filter matches no row, never the table.
func TestIncrementWithoutARecordIDTellsTheAfterHookAFilterThatMatchesNothing(t *testing.T) {
	cb := NewCallback(CallbackOptions{PrimaryKey: func(*http.Request, string) []string { return []string{"id"} }})
	s := newPublishStack(t, publishOpts{hooks: afterHooks(), callback: cb})
	body := `{"model_table":"posts","deltas":{"views":1}}`
	if status, _ := s.publish(t, incPath, "supatype", body); status != http.StatusOK {
		t.Fatalf("status = %d, want the call passed to the function", status)
	}
	s.server.Close()
	events, payloads := s.hooks()
	if len(events) != 1 {
		t.Fatalf("events = %v, want one afterChange", events)
	}
	if got := string(payloads[0]["filter"]); got != `"id=eq."` {
		t.Fatalf("filter = %s, want one that selects the empty key and so no row", got)
	}
}
