package gateway

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// restThrough serves one request through the REST mount's proxy options, in front of an upstream that
// answers as PostgREST would, and returns the answer the caller sees and what the upstream was sent.
func restThrough(t *testing.T, method string, upstream http.HandlerFunc, hdr http.Header) (*httptest.ResponseRecorder, http.Header) {
	t.Helper()
	var seen http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		upstream(w, r)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, "/rest/v1/interface", strings.NewReader(`{}`))
	for k, v := range hdr {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	upstreamProxy(u, withWriteRuleAnswers()).ServeHTTP(rec, req)
	return rec, seen
}

func postgrestError(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// PostgREST hands the version headers to the trigger as request.headers, so the proxy must pass them on
// as they are, with any other header it does not know.
func TestTheRESTProxyForwardsTheVersionHeadersUnchanged(t *testing.T) {
	_, seen := restThrough(t, http.MethodPatch, postgrestError(200, `[]`), http.Header{
		"Supatype-Version-Bump":     {"minor"},
		"Supatype-Change-Summary":   {"Added a field, with a comma"},
		"Supatype-Expected-Version": {"1.0.1"},
		"Supatype-Something-Else":   {"kept"},
	})
	for k, v := range map[string]string{
		"Supatype-Version-Bump": "minor", "Supatype-Change-Summary": "Added a field, with a comma",
		"Supatype-Expected-Version": "1.0.1", "Supatype-Something-Else": "kept",
	} {
		if got := seen.Get(k); got != v {
			t.Errorf("%s reached PostgREST as %q, want %q", k, got, v)
		}
	}
}

const (
	pgrestConflict = `{"code":"PT409","details":"{\"code\":\"version_conflict\",\"table\":\"interface\",\"key\":\"7\",\"expected\":\"1.0.1\",\"current\":\"1.0.2\"}","hint":"Read the record again.","message":"version_conflict"}`
	pgrestFixed    = `{"code":"42501","details":"{\"code\":\"immutable_column\",\"table\":\"interface\",\"column\":\"organization_id\"}","hint":null,"message":"column cannot be changed"}`
)

func TestTheRESTProxyAnswersAStaleSaveWith409AndTheContractBodyWhateverPostgRESTSaid(t *testing.T) {
	for _, status := range []int{400, 409, 500} {
		rec, _ := restThrough(t, http.MethodPatch, postgrestError(status, pgrestConflict), nil)
		got := bodyOf(rec.Body.Bytes())
		want := map[string]any{"code": "version_conflict", "message": "The record changed since it was read.", "expected_version": "1.0.1", "current_version": "1.0.2"}
		if rec.Code != http.StatusConflict || !sameJSON(got, want) {
			t.Errorf("PostgREST %d: %d %v, want 409 %v", status, rec.Code, got, want)
		}
	}
}

func TestTheRESTProxyAnswersAVisibilityRefusalWith403(t *testing.T) {
	for name, tc := range map[string]struct {
		upstream string
		want     map[string]any
	}{
		"a record the writer cannot read": {
			`{"code":"42501","details":"{\"code\":\"record_not_visible\",\"table\":\"interface\",\"key\":\"7\"}","hint":null,"message":"record 7 cannot be read"}`,
			map[string]any{"code": "record_not_visible", "message": "record 7 cannot be read", "key": "7"}},
		"a parent the writer cannot see": {
			`{"code":"42501","details":"{\"code\":\"parent_not_visible\",\"table\":\"f\",\"column\":\"interface_id\"}","hint":null,"message":"names a row that cannot be read"}`,
			map[string]any{"code": "parent_not_visible", "message": "names a row that cannot be read", "column": "interface_id"}},
	} {
		rec, _ := restThrough(t, http.MethodPost, postgrestError(403, tc.upstream), nil)
		if got := bodyOf(rec.Body.Bytes()); rec.Code != http.StatusForbidden || !sameJSON(got, tc.want) {
			t.Errorf("%s: %d %v, want 403 %v", name, rec.Code, got, tc.want)
		}
	}
}

func TestTheRESTProxyAnswersAFixedColumnWith403AndTheContractBody(t *testing.T) {
	rec, _ := restThrough(t, http.MethodPatch, postgrestError(403, pgrestFixed), nil)
	want := map[string]any{"code": "immutable_column", "message": "column cannot be changed", "column": "organization_id"}
	if got := bodyOf(rec.Body.Bytes()); rec.Code != http.StatusForbidden || !sameJSON(got, want) {
		t.Errorf("%d %v, want 403 %v", rec.Code, got, want)
	}
}

// Every other answer is PostgREST's own, byte for byte, including a permission refusal that shares 42501.
func TestTheRESTProxyLeavesEveryOtherAnswerAlone(t *testing.T) {
	plain := `{"code":"42501","details":null,"hint":null,"message":"permission denied for table interface"}`
	for name, tc := range map[string]struct {
		method string
		status int
		body   string
	}{
		"a permission refusal":      {http.MethodPatch, 403, plain},
		"a detail that is not json": {http.MethodPatch, 400, `{"code":"P0001","details":"just words","message":"m"}`},
		"another rule code":         {http.MethodPatch, 400, `{"code":"P0001","details":"{\"code\":\"other\"}","message":"m"}`},
		"a read":                    {http.MethodGet, 400, pgrestConflict},
		"a success":                 {http.MethodPatch, 200, `[{"id":1}]`},
	} {
		t.Run(name, func(t *testing.T) {
			rec, _ := restThrough(t, tc.method, postgrestError(tc.status, tc.body), nil)
			if rec.Code != tc.status || rec.Body.String() != tc.body {
				t.Errorf("answer = %d %s, want %d %s unchanged", rec.Code, rec.Body, tc.status, tc.body)
			}
		})
	}
}

func TestTheRuleRewriteComposesWithAnEarlierRewrite(t *testing.T) {
	o := proxy.ProxyOpts{}
	called := false
	o.ModifyResponse = func(*http.Response) error { called = true; return nil }
	withWriteRuleAnswers()(&o)
	resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}
	if err := o.ModifyResponse(resp); err != nil || !called {
		t.Fatalf("the earlier rewrite was dropped: called=%v err=%v", called, err)
	}
}

// An earlier rewrite that fails stops the chain: its error is the proxy's, and the rule rewrite never runs.
func TestTheRuleRewriteStopsAtAnEarlierRewritesError(t *testing.T) {
	o := proxy.ProxyOpts{}
	boom := errors.New("earlier rewrite failed")
	o.ModifyResponse = func(*http.Response) error { return boom }
	withWriteRuleAnswers()(&o)
	resp := ruleResponse(io.NopCloser(strings.NewReader(pgrestFixed)))
	if err := o.ModifyResponse(resp); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the earlier rewrite's", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want PostgREST's 400 left alone", resp.StatusCode)
	}
}

// ruleResponse is a failed PATCH answered with JSON, the shape a write rule's error comes back in.
func ruleResponse(body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       body,
		Request:    httptest.NewRequest(http.MethodPatch, "/rest/v1/interface", nil),
	}
}

// A body too long to be a rule's error, or not JSON at all, reaches the caller whole.
func TestTheRuleRewriteLeavesALongOrUnreadableBodyWhole(t *testing.T) {
	long := `{"message":"` + strings.Repeat("x", maxRuleErrorBody) + `"}`
	for name, body := range map[string]string{"too long": long, "not json": "<html>bad gateway</html>"} {
		t.Run(name, func(t *testing.T) {
			resp := ruleResponse(io.NopCloser(strings.NewReader(body)))
			if err := rewriteWriteRule(resp); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			if err != nil || string(got) != body || resp.StatusCode != http.StatusBadRequest {
				t.Errorf("answer = %d %.40q (%v), want 400 and the body unchanged", resp.StatusCode, got, err)
			}
		})
	}
}

// failingBody fails every read and every close, as a connection dropped mid-answer does.
type failingBody struct{ err error }

func (f failingBody) Read([]byte) (int, error) { return 0, f.err }
func (f failingBody) Close() error             { return f.err }

// A body that cannot be read, or closed once read, fails the rewrite with that error.
func TestTheRuleRewriteReportsABodyThatFails(t *testing.T) {
	broken := errors.New("connection reset")
	if err := rewriteWriteRule(ruleResponse(failingBody{broken})); !errors.Is(err, broken) {
		t.Errorf("a failed read: err = %v, want %v", err, broken)
	}
	resp := ruleResponse(readAndClose{Reader: strings.NewReader(pgrestFixed), Closer: failingBody{broken}})
	if err := rewriteWriteRule(resp); !errors.Is(err, broken) {
		t.Errorf("a failed close: err = %v, want %v", err, broken)
	}
}
