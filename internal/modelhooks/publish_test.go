package modelhooks

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const draftData = `{"id":"p1","title":"Draft title","body":"Draft body"}`

// fakeDrafts stands in for the snapshot read, so no database is needed.
type fakeDrafts struct {
	mu      sync.Mutex
	data    string
	err     error
	calls   int
	table   string
	record  string
	ref     RecordRef
	version *int
	bearer  string
}

func (f *fakeDrafts) Load(req *http.Request, table string, ref RecordRef, version *int) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.table, f.record, f.ref, f.version = table, ref.ID, ref, version
	f.bearer = req.Header.Get("Authorization")
	if f.err != nil {
		return nil, f.err
	}
	return json.RawMessage(f.data), nil
}

func (f *fakeDrafts) called() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

type publishStack struct {
	server        *httptest.Server
	drafts        *fakeDrafts
	mu            sync.Mutex
	hookEvents    []string
	hookPayloads  []map[string]json.RawMessage
	upstreamCalls int
	upstreamBody  string
}

type publishOpts struct {
	hooks      map[string]TableHooksView
	validators map[string]TableValidatorsView
	hookFn     http.HandlerFunc
	upstream   int
	noDrafts   bool
	callback   *Callback
	shapes     ShapeFunc
}

func newPublishStack(t *testing.T, o publishOpts) *publishStack {
	t.Helper()
	s := &publishStack{drafts: &fakeDrafts{data: draftData}}
	if o.upstream == 0 {
		o.upstream = http.StatusOK
	}

	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var p map[string]json.RawMessage
		_ = json.Unmarshal(raw, &p)
		s.mu.Lock()
		s.hookEvents = append(s.hookEvents, r.Header.Get("X-Supatype-Hook"))
		s.hookPayloads = append(s.hookPayloads, p)
		s.mu.Unlock()
		if o.hookFn != nil {
			o.hookFn(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(fn.Close)

	rest := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.upstreamCalls++
		s.upstreamBody = string(raw)
		s.mu.Unlock()
		w.WriteHeader(o.upstream)
		_, _ = w.Write([]byte(`{"status":"published"}`))
	})

	opts := Options{
		Dispatcher: NewDispatcher(nil, ""),
		Hooks:      func(*http.Request) map[string]TableHooksView { return o.hooks },
		Validators: func(*http.Request) map[string]TableValidatorsView { return o.validators },
		ResolveURL: func(*http.Request, string) (string, error) { return fn.URL, nil },
		Claims:     func(*http.Request) *Claims { return &Claims{Sub: "user-1", Role: "authenticated"} },
		RequestID:  func(*http.Request) string { return "req-1" },
	}
	opts.Callback = o.callback
	if o.shapes != nil {
		opts.AfterRows = &AfterRows{Shapes: func(*http.Request) ShapeFunc { return o.shapes }}
	}
	if !o.noDrafts {
		opts.Drafts = s.drafts
	}
	s.server = httptest.NewServer(Middleware(opts)(rest))
	t.Cleanup(s.server.Close)
	return s
}

func (s *publishStack) publish(t *testing.T, path, profile, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer caller-token")
	if profile != "" {
		req.Header.Set("Content-Profile", profile)
	}
	res, err := s.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(out)
}

func (s *publishStack) upstream() (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upstreamCalls, s.upstreamBody
}

func (s *publishStack) hooks() ([]string, []map[string]json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hookEvents...), append([]map[string]json.RawMessage(nil), s.hookPayloads...)
}

func (s *publishStack) waitForHooks(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if events, _ := s.hooks(); len(events) >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	events, _ := s.hooks()
	t.Fatalf("hook calls = %v, want %d", events, n)
}

const publishBody = `{"model_table":"posts","record_id":"p1"}`

func rejectingHook(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func TestPublishRunsBeforeChangeHookOnTheDraft(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: rejectingHook(409, `{"message":"needs review"}`)})

	status, body := s.publish(t, "/rpc/publish", "supatype", publishBody)

	if status != 409 || body != `{"message":"needs review"}` {
		t.Fatalf("got %d %q, want the hook's own 409", status, body)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("a refused publish still reached the database")
	}
	events, payloads := s.hooks()
	if len(events) != 1 || events[0] != EventBeforeChange {
		t.Fatalf("events = %v, want one beforeChange", events)
	}
	p := payloads[0]
	if string(p["table"]) != `"posts"` || string(p["operation"]) != `"update"` {
		t.Fatalf("payload table/operation = %s %s", p["table"], p["operation"])
	}
	if string(p["patch"]) != draftData {
		t.Fatalf("patch = %s, want the draft's data, not the publish arguments", p["patch"])
	}
	if s.drafts.table != "posts" || s.drafts.record != "p1" || s.drafts.version != nil {
		t.Fatalf("draft read for %q %q %v", s.drafts.table, s.drafts.record, s.drafts.version)
	}
	if s.drafts.bearer != "Bearer caller-token" {
		t.Fatalf("draft read lost the caller's identity: %q", s.drafts.bearer)
	}
}

func TestPublishNamesTheVersionItReads(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})

	status, _ := s.publish(t, "/rpc/publish", "supatype", `{"model_table":"posts","record_id":"p1","version":3,"locales":["en"]}`)

	if status != 200 {
		t.Fatalf("status = %d", status)
	}
	if s.drafts.version == nil || *s.drafts.version != 3 {
		t.Fatalf("version read = %v, want 3", s.drafts.version)
	}
}

func TestPublishRefusedHookLooksLikeARefusedRestUpdate(t *testing.T) {
	hook := rejectingHook(422, `{"message":"no"}`)
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: hook})
	pubStatus, pubBody := s.publish(t, "/rpc/publish", "supatype", publishBody)

	patch := newStack(t, beforeHooks("moderate"), hook, nil)
	res := do(t, patch, http.MethodPatch, "/posts?id=eq.p1", `{"title":"x"}`)
	restBody, _ := io.ReadAll(res.Body)

	if pubStatus != res.StatusCode || pubBody != string(restBody) {
		t.Fatalf("publish refusal %d %q differs from REST refusal %d %q", pubStatus, pubBody, res.StatusCode, restBody)
	}
}

func TestPublishForwardsTheOriginalBodyWhenTheHookAccepts(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})

	status, _ := s.publish(t, "/rpc/publish", "supatype", publishBody)

	if status != 200 {
		t.Fatalf("status = %d", status)
	}
	if calls, body := s.upstream(); calls != 1 || body != publishBody {
		t.Fatalf("upstream calls=%d body=%q, want the untouched publish call", calls, body)
	}
}

func TestPublishRunsFieldValidatorsOnTheDraft(t *testing.T) {
	validators := map[string]TableValidatorsView{"posts": {"title": HookConfigEntry{Function: "check_title"}}}
	s := newPublishStack(t, publishOpts{
		validators: validators,
		hookFn:     rejectingHook(422, `{"message":"too shouty"}`),
	})

	status, body := s.publish(t, "/rpc/publish", "supatype", publishBody)

	if status != 422 || !strings.Contains(body, `"field":"title"`) || !strings.Contains(body, "too shouty") {
		t.Fatalf("got %d %q, want a 422 naming the title field", status, body)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("a refused publish still reached the database")
	}
	_, payloads := s.hooks()
	if len(payloads) != 1 || string(payloads[0]["value"]) != `"Draft title"` || string(payloads[0]["operation"]) != `"update"` {
		t.Fatalf("validator payload = %v", payloads)
	}
}

func TestPublishRefusesAHookThatChangesTheData(t *testing.T) {
	s := newPublishStack(t, publishOpts{
		hooks: beforeHooks("moderate"),
		hookFn: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"patch":{"title":"Cleaned"}}`))
		},
	})

	status, body := s.publish(t, "/rpc/publish", "supatype", publishBody)

	if status != http.StatusUnprocessableEntity || !strings.Contains(body, "change the data") {
		t.Fatalf("got %d %q, want a 422 saying a hook cannot change a published draft", status, body)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("a publish whose hook wanted changes still went ahead as-is")
	}
}

func TestPublishFiresTheAfterHookOnlyOnSuccess(t *testing.T) {
	hooks := map[string]TableHooksView{"posts": {EventAfterChange: HookConfigEntry{Function: "notify"}}}

	ok := newPublishStack(t, publishOpts{hooks: hooks})
	if status, _ := ok.publish(t, "/rpc/publish", "supatype", publishBody); status != 200 {
		t.Fatalf("status = %d", status)
	}
	ok.waitForHooks(t, 1)
	events, payloads := ok.hooks()
	if events[0] != EventAfterChange || string(payloads[0]["operation"]) != `"update"` {
		t.Fatalf("after hook got %v %s", events, payloads[0]["operation"])
	}

	failed := newPublishStack(t, publishOpts{hooks: hooks, upstream: http.StatusForbidden})
	if status, _ := failed.publish(t, "/rpc/publish", "supatype", publishBody); status != http.StatusForbidden {
		t.Fatalf("status = %d", status)
	}
	time.Sleep(100 * time.Millisecond)
	if events, _ := failed.hooks(); len(events) != 0 {
		t.Fatalf("after hook fired for a publish that failed: %v", events)
	}
}

func TestPublishLeavesOtherCallsAlone(t *testing.T) {
	cases := []struct{ name, path, profile, body string }{
		{"another rpc", "/rpc/restore_version", "supatype", publishBody},
		{"another profile", "/rpc/publish", "public", publishBody},
		{"no profile", "/rpc/publish", "", publishBody},
		{"a table with no hooks", "/rpc/publish", "supatype", `{"model_table":"comments","record_id":"c1"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: rejectingHook(409, `{}`)})
			status, _ := s.publish(t, c.path, c.profile, c.body)
			if status != 200 {
				t.Fatalf("status = %d, want the call forwarded", status)
			}
			if calls, body := s.upstream(); calls != 1 || body != c.body {
				t.Fatalf("upstream calls=%d body=%q", calls, body)
			}
			if events, _ := s.hooks(); len(events) != 0 || s.drafts.called() != 0 {
				t.Fatalf("hooks %v / draft reads %d for a call that is not a hooked publish", events, s.drafts.called())
			}
		})
	}
}

func TestPublishWithNoVersionVisibleGoesToTheFunction(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: rejectingHook(409, `{}`)})
	s.drafts.err = ErrNoDraft

	status, _ := s.publish(t, "/rpc/publish", "supatype", publishBody)

	if status != 200 {
		t.Fatalf("status = %d, want the call forwarded for the function to refuse", status)
	}
	if events, _ := s.hooks(); len(events) != 0 {
		t.Fatalf("a hook judged a draft that does not exist: %v", events)
	}
}

func TestPublishFailsClosedWhenTheDraftCannotBeRead(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
	s.drafts.err = errors.New("PostgREST answered 500")

	status, body := s.publish(t, "/rpc/publish", "supatype", publishBody)

	if status != http.StatusServiceUnavailable || !strings.Contains(body, "not applied") {
		t.Fatalf("got %d %q", status, body)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("an unchecked publish went ahead")
	}
}

func TestPublishFailsClosedWithoutADraftLoader(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), noDrafts: true})

	status, _ := s.publish(t, "/rpc/publish", "supatype", publishBody)

	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", status)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("an unchecked publish went ahead")
	}
}

func TestPublishRefusesArgumentsItCannotRead(t *testing.T) {
	for name, body := range map[string]string{
		"not json":    `model_table=posts&record_id=p1`,
		"an array":    `[{"model_table":"posts","record_id":"p1"}]`,
		"no table":    `{"record_id":"p1"}`,
		"no record":   `{"model_table":"posts"}`,
		"bad version": `{"model_table":"posts","record_id":"p1","version":"latest"}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
			status, _ := s.publish(t, "/rpc/publish", "supatype", body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", status)
			}
			if calls, _ := s.upstream(); calls != 0 {
				t.Fatal("a call the hooks could not read still reached the database")
			}
		})
	}
}

func TestPublishReadsAVersionTheWayPostgRESTDoes(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})

	s.publish(t, "/rpc/publish", "supatype", `{"model_table":"posts","record_id":"p1","version":"4"}`)

	if s.drafts.version == nil || *s.drafts.version != 4 {
		t.Fatalf("version read = %v, want 4: a string the database accepts must not escape the hooks", s.drafts.version)
	}
}

func TestPublishTellsTheHookWhichRecordItIs(t *testing.T) {
	cb := NewCallback(CallbackOptions{PrimaryKey: func(*http.Request, string) []string { return []string{"id"} }})
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), callback: cb})

	s.publish(t, "/rpc/publish", "supatype", publishBody)

	_, payloads := s.hooks()
	if string(payloads[0]["filter"]) != `"id=eq.p1"` {
		t.Fatalf("filter = %s", payloads[0]["filter"])
	}
	if len(payloads[0]["previousPath"]) == 0 {
		t.Fatal("no previous() path for a record that can be named by key")
	}
}

func TestPublishWithoutAKnownKeyGetsNoPrevious(t *testing.T) {
	cb := NewCallback(CallbackOptions{})
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), callback: cb})

	s.publish(t, "/rpc/publish", "supatype", publishBody)

	_, payloads := s.hooks()
	if _, has := payloads[0]["previousPath"]; has {
		t.Fatalf("previous() would have read the whole table: %s", payloads[0]["previousPath"])
	}
}

const unpublishBody = `{"model_table":"posts","record_id":"p1","locales":["fr"]}`

func TestUnpublishRunsBeforeChangeHookAndNothingElse(t *testing.T) {
	validators := map[string]TableValidatorsView{"posts": {"title": HookConfigEntry{Function: "check_title"}}}
	s := newPublishStack(t, publishOpts{
		hooks: beforeHooks("moderate"), validators: validators,
		hookFn: rejectingHook(409, `{"message":"keep it live"}`),
	})

	status, body := s.publish(t, "/rpc/unpublish", "supatype", unpublishBody)

	if status != 409 || body != `{"message":"keep it live"}` {
		t.Fatalf("got %d %q, want the hook's own 409", status, body)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("a refused unpublish still reached the database")
	}
	events, payloads := s.hooks()
	if len(events) != 1 || events[0] != EventBeforeChange {
		t.Fatalf("events = %v, want one beforeChange and no validator", events)
	}
	p := payloads[0]
	if string(p["table"]) != `"posts"` || string(p["operation"]) != `"update"` {
		t.Fatalf("payload table/operation = %s %s", p["table"], p["operation"])
	}
	if string(p["patch"]) != `{"locales":["fr"]}` {
		t.Fatalf("patch = %s, want the locales being taken offline", p["patch"])
	}
	if s.drafts.called() != 0 {
		t.Fatal("an unpublish read a draft it does not need")
	}
}

func TestUnpublishWithNoLocalesNamesNullMeaningAll(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})

	s.publish(t, "/rpc/unpublish", "supatype", `{"model_table":"posts","record_id":"p1"}`)

	_, payloads := s.hooks()
	if len(payloads) != 1 || string(payloads[0]["patch"]) != `{"locales":null}` {
		t.Fatalf("payloads = %v", payloads)
	}
}

func TestUnpublishForwardsTheOriginalBodyWhenTheHookAccepts(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})

	status, _ := s.publish(t, "/rpc/unpublish", "supatype", unpublishBody)

	if calls, body := s.upstream(); status != 200 || calls != 1 || body != unpublishBody {
		t.Fatalf("status %d upstream calls=%d body=%q", status, calls, body)
	}
}

func TestUnpublishRefusesAHookThatChangesTheData(t *testing.T) {
	s := newPublishStack(t, publishOpts{
		hooks: beforeHooks("moderate"),
		hookFn: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"patch":{"locales":["en"]}}`))
		},
	})

	status, body := s.publish(t, "/rpc/unpublish", "supatype", unpublishBody)

	if status != http.StatusUnprocessableEntity || !strings.Contains(body, "change the data") {
		t.Fatalf("got %d %q", status, body)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("an unpublish whose hook wanted changes still went ahead")
	}
}

func TestUnpublishFiresTheAfterHookOnlyOnSuccess(t *testing.T) {
	hooks := map[string]TableHooksView{"posts": {EventAfterChange: HookConfigEntry{Function: "notify"}}}

	ok := newPublishStack(t, publishOpts{hooks: hooks})
	ok.publish(t, "/rpc/unpublish", "supatype", unpublishBody)
	ok.waitForHooks(t, 1)
	events, payloads := ok.hooks()
	if events[0] != EventAfterChange || string(payloads[0]["operation"]) != `"update"` {
		t.Fatalf("after hook got %v", events)
	}

	failed := newPublishStack(t, publishOpts{hooks: hooks, upstream: http.StatusForbidden})
	failed.publish(t, "/rpc/unpublish", "supatype", unpublishBody)
	time.Sleep(100 * time.Millisecond)
	if events, _ := failed.hooks(); len(events) != 0 {
		t.Fatalf("after hook fired for an unpublish that failed: %v", events)
	}
}

func TestUnpublishFailsClosedWhenItCannotBeChecked(t *testing.T) {
	// Arguments that cannot be read.
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
	if status, _ := s.publish(t, "/rpc/unpublish", "supatype", `model_table=posts`); status != http.StatusBadRequest {
		t.Fatalf("unreadable arguments: status = %d, want 400", status)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("an unreadable unpublish reached the database")
	}

	// A hook that cannot be reached.
	down := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate", HookConfigEntry{Function: "moderate", OnUnavailable: "reject"}), hookFn: rejectingHook(500, `x`)})
	if status, _ := down.publish(t, "/rpc/unpublish", "supatype", unpublishBody); status != http.StatusServiceUnavailable {
		t.Fatalf("unavailable hook: status = %d, want 503", status)
	}
	if calls, _ := down.upstream(); calls != 0 {
		t.Fatal("an unchecked unpublish went ahead")
	}
}

func TestUnpublishLeavesOtherCallsAlone(t *testing.T) {
	for name, c := range map[string]struct{ profile, body string }{
		"another profile":       {"public", unpublishBody},
		"a table with no hooks": {"supatype", `{"model_table":"comments","record_id":"c1"}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: rejectingHook(409, `{}`)})
			status, _ := s.publish(t, "/rpc/unpublish", c.profile, c.body)
			if events, _ := s.hooks(); status != 200 || len(events) != 0 {
				t.Fatalf("status %d hooks %v", status, events)
			}
		})
	}
}
