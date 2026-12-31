package modelhooks

import (
	"net/http"
	"strings"
	"testing"
)

const scheduleBody = `{"model_table":"posts","record_id":"p1","at":"2027-01-01T09:00:00Z","version":2}`

// Scheduling a publish records an intent the scheduler later acts on as the job's owner, past every
// hook, so the draft is judged when it is scheduled, exactly as a publish judges it.
func TestSchedulePublishRunsTheBeforeChangeHookOnTheDraft(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: rejectingHook(409, `{"message":"needs review"}`)})

	status, body := s.publish(t, "/rpc/schedule_publish", "supatype", scheduleBody)

	if status != 409 || body != `{"message":"needs review"}` {
		t.Fatalf("got %d %q, want the hook's own 409", status, body)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("a refused schedule still reached the database")
	}
	_, payloads := s.hooks()
	if len(payloads) != 1 || string(payloads[0]["patch"]) != draftData {
		t.Fatalf("hook payloads = %v, want the draft's data", payloads)
	}
	if s.drafts.version == nil || *s.drafts.version != 2 {
		t.Fatalf("draft read for version %v, want 2", s.drafts.version)
	}
}

func TestSchedulePublishRunsFieldValidatorsAndRefusesChangedData(t *testing.T) {
	validators := map[string]TableValidatorsView{"posts": {"title": HookConfigEntry{Function: "check_title"}}}
	s := newPublishStack(t, publishOpts{validators: validators, hookFn: rejectingHook(422, `{"message":"too shouty"}`)})
	status, body := s.publish(t, "/rpc/schedule_publish", "supatype", scheduleBody)
	if status != 422 || !strings.Contains(body, `"field":"title"`) {
		t.Fatalf("got %d %q, want a 422 naming the title field", status, body)
	}

	changing := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"patch":{"title":"Cleaned"}}`))
	}})
	if status, _ := changing.publish(t, "/rpc/schedule_publish", "supatype", scheduleBody); status != http.StatusUnprocessableEntity {
		t.Fatalf("a hook that changes the data of a schedule: status %d, want 422", status)
	}
	if calls, _ := changing.upstream(); calls != 0 {
		t.Fatal("a refused schedule still reached the database")
	}
}

func TestSchedulePublishGoesThroughWhenTheHookAcceptsAndFiresNoAfterHook(t *testing.T) {
	hooks := map[string]TableHooksView{"posts": {
		EventBeforeChange: HookConfigEntry{Function: "moderate"}, EventAfterChange: HookConfigEntry{Function: "notify"},
	}}
	s := newPublishStack(t, publishOpts{hooks: hooks})
	if status, _ := s.publish(t, "/rpc/schedule_publish", "supatype", scheduleBody); status != 200 {
		t.Fatalf("status = %d", status)
	}
	if calls, body := s.upstream(); calls != 1 || body != scheduleBody {
		t.Fatalf("upstream calls=%d body=%q, want the untouched call", calls, body)
	}
	if events, _ := s.hooks(); len(events) != 1 || events[0] != EventBeforeChange {
		t.Fatalf("events = %v: nothing goes live at schedule time, so only the before hook runs", events)
	}
}

func TestSchedulePublishFailsClosedWithoutADraftLoader(t *testing.T) {
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), noDrafts: true})
	if status, _ := s.publish(t, "/rpc/schedule_publish", "supatype", scheduleBody); status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", status)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("an unchecked schedule went through")
	}
}

// create_record writes the live row of a model with drafts, so it owes what an insert owes.
func TestCreateRecordRunsValidatorsAndTheBeforeHookAsAnInsert(t *testing.T) {
	const body = `{"model_table":"posts","data":{"title":"Hello","body":"x"}}`
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: rejectingHook(409, `{"message":"no"}`)})
	status, out := s.publish(t, "/rpc/create_record", "supatype", body)
	if status != 409 || out != `{"message":"no"}` {
		t.Fatalf("got %d %q, want the hook's own 409", status, out)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("a refused create still reached the database")
	}
	_, payloads := s.hooks()
	if len(payloads) != 1 || string(payloads[0]["operation"]) != `"insert"` || string(payloads[0]["rows"]) != `[{"title":"Hello","body":"x"}]` {
		t.Fatalf("payloads = %v, want an insert of the record", payloads)
	}

	validators := map[string]TableValidatorsView{"posts": {"title": HookConfigEntry{Function: "check_title"}}}
	v := newPublishStack(t, publishOpts{validators: validators, hookFn: rejectingHook(422, `{"message":"too shouty"}`)})
	if status, out := v.publish(t, "/rpc/create_record", "supatype", body); status != 422 || !strings.Contains(out, `"field":"title"`) {
		t.Fatalf("got %d %q, want a 422 naming title", status, out)
	}
}

func TestCreateRecordsRunsTheHooksOnTheWholeBatch(t *testing.T) {
	const body = `{"model_table":"posts","data":[{"title":"a"},{"title":"b"}]}`
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: rejectingHook(409, `{}`)})
	if status, _ := s.publish(t, "/rpc/create_records", "supatype", body); status != 409 {
		t.Fatalf("status = %d, want 409", status)
	}
	if calls, _ := s.upstream(); calls != 0 {
		t.Fatal("a refused batch still reached the database")
	}
	_, payloads := s.hooks()
	if len(payloads) != 1 || string(payloads[0]["rows"]) != `[{"title":"a"},{"title":"b"}]` {
		t.Fatalf("payloads = %v, want the batch", payloads)
	}
}

func TestCreateRecordForwardsTheCallWhenTheHookAcceptsAndTakesAChangedRecord(t *testing.T) {
	const body = `{"model_table":"posts","data":{"title":"Hello"}}`
	ok := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
	if status, _ := ok.publish(t, "/rpc/create_record", "supatype", body); status != 200 {
		t.Fatalf("status = %d", status)
	}
	if calls, got := ok.upstream(); calls != 1 || got != body {
		t.Fatalf("upstream calls=%d body=%q, want the untouched call", calls, got)
	}

	replacing := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"rows":[{"title":"Cleaned"}]}`))
	}})
	if status, _ := replacing.publish(t, "/rpc/create_record", "supatype", body); status != 200 {
		t.Fatalf("status = %d", status)
	}
	if _, got := replacing.upstream(); !strings.Contains(got, `"Cleaned"`) || !strings.Contains(got, `"model_table":"posts"`) || strings.Contains(got, "Hello") {
		t.Fatalf("upstream body = %q, want the hook's record in the call", got)
	}

	many := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"rows":[{"title":"A"},{"title":"B"}]}`))
	}})
	if status, _ := many.publish(t, "/rpc/create_record", "supatype", body); status != http.StatusUnprocessableEntity {
		t.Fatalf("a hook that turns one record into two: status %d, want 422", status)
	}
}

func TestCreateRecordLeavesOtherCallsAndTablesAlone(t *testing.T) {
	cases := []struct{ name, path, profile, body string }{
		{"another profile", "/rpc/create_record", "public", `{"model_table":"posts","data":{}}`},
		{"a table with no hooks", "/rpc/create_record", "supatype", `{"model_table":"comments","data":{}}`},
		{"create_draft", "/rpc/create_draft", "supatype", `{"model_table":"posts","record_id":"p1","data":{}}`},
	}
	for _, c := range cases {
		s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: rejectingHook(409, `{}`)})
		if status, _ := s.publish(t, c.path, c.profile, c.body); status != 200 {
			t.Errorf("%s: status = %d, want the call forwarded", c.name, status)
		}
	}
}

func TestManagedCallsRefuseAColumnsQueryParameter(t *testing.T) {
	cases := map[string]struct{ path, body string }{
		"publish":          {"/rpc/publish?columns=model_table,record_id", publishBody},
		"unpublish":        {"/rpc/unpublish?columns=model_table,record_id", unpublishBody},
		"schedule_publish": {"/rpc/schedule_publish?columns=model_table,record_id", scheduleBody},
		"create_record":    {"/rpc/create_record?columns=model_table,data", `{"model_table":"posts","data":{"title":"x"}}`},
		"create_records":   {"/rpc/create_records?columns=model_table,data", `{"model_table":"posts","data":[{"title":"x"}]}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
			status, body := s.publish(t, c.path, "supatype", c.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d %q, want 400", status, body)
			}
			if calls, _ := s.upstream(); calls != 0 {
				t.Fatal("a call naming columns reached the database")
			}
			if events, _ := s.hooks(); len(events) != 0 {
				t.Fatalf("hooks ran for a call naming columns: %v", events)
			}
		})
	}
}

func TestManagedCallsRefuseANamedVersionThatIsNotFound(t *testing.T) {
	for _, path := range []string{"/rpc/publish", "/rpc/schedule_publish"} {
		t.Run(path, func(t *testing.T) {
			s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
			s.drafts.err = ErrNoDraft
			status, body := s.publish(t, path, "supatype", `{"model_table":"posts","record_id":"p1","version":999999}`)
			if status != http.StatusNotFound {
				t.Fatalf("status = %d %q, want 404", status, body)
			}
			if calls, _ := s.upstream(); calls != 0 {
				t.Fatal("a publish for a missing version reached the database")
			}
			if events, _ := s.hooks(); len(events) != 0 {
				t.Fatalf("hooks ran for a missing version: %v", events)
			}
		})
	}
}

func TestCreateRecordFailsClosedOnArgumentsItCannotRead(t *testing.T) {
	cases := map[string]string{
		"not JSON":                  `not json`,
		"no table":                  `{"data":{}}`,
		"data a number":             `{"model_table":"posts","data":7}`,
		"a batch holding a number":  `{"model_table":"posts","data":[1]}`,
		"a record sent to a batch":  `{"model_table":"posts","data":{"title":"x"}}`,
		"a batch sent to a record":  `{"model_table":"posts","data":[{"title":"x"}]}`,
		"an unreadable data member": `{"model_table":"posts","data":"{"}`,
	}
	for name, body := range cases {
		path := "/rpc/create_record"
		switch name {
		case "a record sent to a batch":
			path = "/rpc/create_records"
		}
		s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
		status, _ := s.publish(t, path, "supatype", body)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, status)
		}
		if calls, _ := s.upstream(); calls != 0 {
			t.Errorf("%s: reached the database", name)
		}
	}
}
