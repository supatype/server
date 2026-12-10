package modelhooks

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// postWith sends a call to the stack with extra headers, which publishStack.publish cannot.
func (s *publishStack) postWith(t *testing.T, path, profile, body string, header map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer caller-token")
	req.Header.Set("Content-Profile", profile)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := s.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(out)
}

// A project with no hooks and no validators owes no call a check, so each goes through untouched.
func TestLifecycleCallsPassThroughWhenTheProjectHasNoHooksAtAll(t *testing.T) {
	calls := map[string]string{
		"/rpc/publish":        publishBody,
		"/rpc/unpublish":      publishBody,
		"/rpc/create_record":  `{"model_table":"posts","data":{"title":"x"}}`,
		"/rpc/create_records": `{"model_table":"posts","data":[{"title":"x"}]}`,
		savePath:              savePublish,
	}
	for path, body := range calls {
		s := newPublishStack(t, publishOpts{})
		if status, _ := s.publish(t, path, "supatype", body); status != http.StatusOK {
			t.Errorf("%s: status = %d, want the call passed through", path, status)
		}
		if n, got := s.upstream(); n != 1 || got != body {
			t.Errorf("%s: upstream calls=%d body=%q, want the untouched body once", path, n, got)
		}
		if events, _ := s.hooks(); len(events) != 0 {
			t.Errorf("%s: a hook ran for a project with none: %v", path, events)
		}
	}
}

// A body too big to show a hook is refused whole, not passed on unchecked.
func TestAHookedLifecycleCallWithATooLargeBodyIsRefused(t *testing.T) {
	padding := strings.Repeat("a", int(MaxBodyBytes)+1)
	calls := map[string]string{
		"/rpc/publish":       `{"model_table":"posts","record_id":"p1","pad":"` + padding + `"}`,
		"/rpc/create_record": `{"model_table":"posts","data":{"title":"` + padding + `"}}`,
		savePath:             `{"model_table":"posts","publish":true,"pad":"` + padding + `"}`,
		incPath:              `{"model_table":"posts","record_id":"p1","deltas":{"views":1},"pad":"` + padding + `"}`,
	}
	for path, body := range calls {
		s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
		if status, _ := s.publish(t, path, "supatype", body); status != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: status = %d, want 413", path, status)
		}
		if n, _ := s.upstream(); n != 0 {
			t.Errorf("%s: an oversized call reached the database", path)
		}
	}
}

// An unpublish puts no new data live, so with only field validators on the table nothing is left to
// check, and it must not load a draft or call a hook.
func TestUnpublishOfAModelWithOnlyValidatorsRunsNothing(t *testing.T) {
	s := newPublishStack(t, publishOpts{validators: checkedValidators()})
	status, _ := s.publish(t, "/rpc/unpublish", "supatype", publishBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if n, body := s.upstream(); n != 1 || body != publishBody {
		t.Fatalf("upstream calls=%d body=%q, want the untouched call", n, body)
	}
	if events, _ := s.hooks(); len(events) != 0 {
		t.Fatalf("hooks ran: %v", events)
	}
	if s.drafts.called() != 0 {
		t.Fatal("an unpublish read a draft")
	}
}

// A write already at the deepest hook chain is refused, never run without its hooks.
func TestLifecycleCallsAtTheMaximumHookDepthAreRefused(t *testing.T) {
	deep := map[string]string{HookDepthHeader: strconv.Itoa(MaxHookDepth)}
	calls := map[string]string{
		"/rpc/publish":       publishBody,
		"/rpc/unpublish":     publishBody,
		"/rpc/create_record": `{"model_table":"posts","data":{"title":"x"}}`,
		incPath:              incBody,
	}
	for path, body := range calls {
		s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
		if status, _ := s.postWith(t, path, "supatype", body, deep); status != http.StatusLoopDetected {
			t.Errorf("%s: status = %d, want 508", path, status)
		}
		if n, _ := s.upstream(); n != 0 {
			t.Errorf("%s: a write too deep still reached the database", path)
		}
		if events, _ := s.hooks(); len(events) != 0 {
			t.Errorf("%s: a hook ran too deep: %v", path, events)
		}
	}
}

func TestKeyColumnsAreTheManifestsKeyInOrder(t *testing.T) {
	shapes := func(table string) (TableShape, bool) {
		switch table {
		case "posts":
			return TableShape{PrimaryKey: []string{"id"}}, true
		case "links":
			return TableShape{PrimaryKey: []string{"a", "b"}}, true
		}
		return TableShape{}, false
	}
	h := &hookHandler{opts: Options{AfterRows: &AfterRows{Shapes: func(*http.Request) ShapeFunc { return shapes }}}}
	r := httptest.NewRequest(http.MethodPost, "/rpc/publish", nil)
	if got := h.keyColumns(r, "posts"); !slices.Equal(got, []string{"id"}) {
		t.Fatalf("keyColumns(posts) = %q", got)
	}
	if got := h.keyColumns(r, "links"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("keyColumns(links) = %q", got)
	}
	if got := h.keyColumns(r, "unknown"); len(got) != 0 {
		t.Errorf("keyColumns(unknown) = %q, want none", got)
	}
	if got := publishFilter([]string{"id"}, publishArgs{table: "posts", recordID: "p 1"}); got != "id=eq.p+1" {
		t.Fatalf("publishFilter = %q", got)
	}
	if got := publishFilter([]string{"a", "b"}, publishArgs{table: "links", recordID: "x"}); got != "" {
		t.Fatalf("publishFilter = %q, want none without a single key", got)
	}
}

func replyWithRows(rows string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"rows":` + rows + `}`))
	}
}

// create_record reads an absent record as an empty one, as the function does.
func TestCreateRecordWithNoDataIsShownTheHookAsAnEmptyRecord(t *testing.T) {
	for name, body := range map[string]string{
		"absent": `{"model_table":"posts"}`,
		"null":   `{"model_table":"posts","data":null}`,
	} {
		s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
		if status, _ := s.publish(t, "/rpc/create_record", "supatype", body); status != http.StatusOK {
			t.Fatalf("%s: status = %d", name, status)
		}
		_, payloads := s.hooks()
		if len(payloads) != 1 || string(payloads[0]["rows"]) != `[{}]` {
			t.Fatalf("%s: payloads = %v, want one empty record", name, payloads)
		}
	}
}

func TestCreateRecordsRefusesWhatIsNotAnArrayOfObjects(t *testing.T) {
	for name, body := range map[string]string{
		"no data":      `{"model_table":"posts"}`,
		"null element": `{"model_table":"posts","data":[{"title":"a"},null]}`,
	} {
		s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
		status, msg := s.publish(t, "/rpc/create_records", "supatype", body)
		if status != http.StatusBadRequest || !strings.Contains(msg, "data must be an array of objects") {
			t.Errorf("%s: got %d %q, want 400 naming the array", name, status, msg)
		}
		if n, _ := s.upstream(); n != 0 {
			t.Errorf("%s: reached the database", name)
		}
	}
}

func TestCreateRecordsTakesTheBatchTheHookReturned(t *testing.T) {
	const body = `{"model_table":"posts","data":[{"title":"a"},{"title":"b"}]}`
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: replyWithRows(`[{"title":"A"},{"title":"B"}]`)})
	if status, _ := s.publish(t, "/rpc/create_records", "supatype", body); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if _, got := s.upstream(); !strings.Contains(got, `[{"title":"A"},{"title":"B"}]`) || strings.Contains(got, `"a"`) {
		t.Fatalf("upstream body = %q, want the hook's batch", got)
	}

	bad := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: replyWithRows(`[1]`)})
	if status, _ := bad.publish(t, "/rpc/create_records", "supatype", body); status != http.StatusUnprocessableEntity {
		t.Fatalf("a hook that returned a batch of non-records: status %d, want 422", status)
	}
	if n, _ := bad.upstream(); n != 0 {
		t.Fatal("a refused batch reached the database")
	}
}

func TestCreateRecordTakesTheRecordAsAnObjectToo(t *testing.T) {
	const body = `{"model_table":"posts","data":{"title":"a"}}`
	s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate"), hookFn: replyWithRows(`{"title":"Object"}`)})
	if status, _ := s.publish(t, "/rpc/create_record", "supatype", body); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if _, got := s.upstream(); !strings.Contains(got, `"Object"`) || strings.Contains(got, `"a"`) {
		t.Fatalf("upstream body = %q, want the hook's record", got)
	}
}

func TestReplacementRecordsJudgesWhatAHookReturned(t *testing.T) {
	cases := []struct {
		name string
		rows string
		many bool
		ok   bool
	}{
		{"a batch for a batch", ` [{"a":1}] `, true, true},
		{"a record for a batch", `{"a":1}`, true, false},
		{"an object for a record", `{"a":1}`, false, true},
		{"one row for a record", `[{"a":1}]`, false, true},
		{"two rows for a record", `[{"a":1},{"a":2}]`, false, false},
		{"a non-record row", `[1]`, false, false},
		{"not JSON", `nope`, false, false},
	}
	for _, tc := range cases {
		got, ok := replacementRecords([]byte(tc.rows), tc.many)
		if ok != tc.ok {
			t.Errorf("%s: ok = %v, want %v", tc.name, ok, tc.ok)
		}
		if ok && strings.ContainsAny(string(got), " ") && tc.name != "a batch for a batch" {
			t.Errorf("%s: %q was not trimmed", tc.name, got)
		}
	}
}

// With only validators on the table there is no before hook, so an accepted create goes on untouched.
func TestCreateRecordWithOnlyValidatorsGoesThroughWhenTheyAccept(t *testing.T) {
	const body = `{"model_table":"posts","data":{"title":"Fine"}}`
	s := newPublishStack(t, publishOpts{validators: checkedValidators()})
	if status, _ := s.publish(t, "/rpc/create_record", "supatype", body); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if n, got := s.upstream(); n != 1 || got != body {
		t.Fatalf("upstream calls=%d body=%q, want the untouched call", n, got)
	}
	if events, _ := s.hooks(); len(events) != 1 {
		t.Fatalf("hook calls = %v, want the one validator", events)
	}
}

func TestSaveDraftsOfAnObjectWithNoReadableTablePassesToTheFunction(t *testing.T) {
	for name, body := range map[string]string{
		"no model_table":   `{"publish":true}`,
		"a non-text table": `{"model_table":{"a":1},"publish":true}`,
	} {
		s := newPublishStack(t, publishOpts{hooks: beforeHooks("moderate")})
		if status, _ := s.publish(t, savePath, "supatype", body); status != http.StatusOK {
			t.Errorf("%s: status = %d, want the call passed to the function", name, status)
		}
		if n, got := s.upstream(); n != 1 || got != body {
			t.Errorf("%s: upstream calls=%d body=%q, want the untouched body", name, n, got)
		}
	}
}

func respond(status int, body io.Reader) doerFunc {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(body)}, nil
	}
}

func loaderWith(base string, client Doer) *PostgRESTDrafts {
	return NewPostgRESTDrafts(func(*http.Request) string { return base }, nil, client)
}

func TestDraftsRefusesWhatItCannotReadSafely(t *testing.T) {
	big := strings.NewReader(`[{"data":"` + strings.Repeat("a", int(MaxBodyBytes)) + `"}]`)
	cases := []struct {
		name   string
		loader *PostgRESTDrafts
		want   string
	}{
		{"no PostgREST URL", loaderWith("/", respond(200, strings.NewReader(`[]`))), "no PostgREST URL"},
		{"a URL that cannot be requested", loaderWith("http://[bad", respond(200, strings.NewReader(`[]`))), "missing"},
		{"the read fails", loaderWith("http://rest", doerFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("refused") })), "refused"},
		{"the body fails midway", loaderWith("http://rest", respond(200, failingReader{})), "connection reset"},
		{"the draft is too large", loaderWith("http://rest", respond(200, big)), "larger than a hook can be shown"},
	}
	for _, tc := range cases {
		_, err := tc.loader.Load(callerRequest(), "posts", RecordRef{ID: "p1"}, nil)
		if err == nil || errors.Is(err, ErrNoDraft) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want a failure naming %q", tc.name, err, tc.want)
		}
	}
}

func TestDraftsWithoutASchemaOrTokenSendsNeitherHeader(t *testing.T) {
	var seen *http.Request
	loader := NewPostgRESTDrafts(func(*http.Request) string { return "http://rest" }, func(*http.Request) string { return "" },
		doerFunc(func(r *http.Request) (*http.Response, error) {
			seen = r
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[{"data":{"a":1}}]`))}, nil
		}))
	anonymous := httptest.NewRequest(http.MethodPost, "/rpc/publish", nil)
	if _, err := loader.Load(anonymous, "posts", RecordRef{ID: "p1"}, nil); err != nil {
		t.Fatal(err)
	}
	if seen.Header.Get("Authorization") != "" || seen.Header.Get("Accept-Profile") != "" {
		t.Fatalf("headers = %v, want neither a token nor a profile", seen.Header)
	}
}
