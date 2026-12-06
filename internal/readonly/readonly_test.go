package readonly

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

const postgrestReadOnly = `{"code":"25006","details":null,"hint":null,"message":"cannot execute INSERT in a read-only transaction"}`

// upstreamResponse is what a reverse proxy hands RewriteResponse.
func upstreamResponse(status int, contentType, body string) *http.Response {
	rec := httptest.NewRecorder()
	if contentType != "" {
		rec.Header().Set("Content-Type", contentType)
	}
	rec.WriteHeader(status)
	_, _ = io.WriteString(rec, body)
	return rec.Result()
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the body: %v", err)
	}
	return string(b)
}

func TestPostgRESTReadOnlyErrorBecomesThePlanLimitRefusal(t *testing.T) {
	resp := upstreamResponse(http.StatusMethodNotAllowed, "application/json; charset=utf-8", postgrestReadOnly)
	if err := RewriteResponse(resp); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
	body := readBody(t, resp)
	for _, want := range []string{`"error":"database_limit_reached"`, `"code":"database_limit_reached"`, `"statusCode":403`, "read-only", "Supatype Cloud"} {
		if !strings.Contains(body, want) {
			t.Errorf("body %s lacks %s", body, want)
		}
	}
	if strings.Contains(body, "25006") || strings.Contains(body, "INSERT") {
		t.Errorf("body leaks the database error: %s", body)
	}
	if got := resp.Header.Get("Content-Length"); got != fmt.Sprint(len(body)) {
		t.Errorf("Content-Length = %s, body is %d bytes", got, len(body))
	}
}

func TestAnyOtherUpstreamResponseGoesOnUnchanged(t *testing.T) {
	long := `{"code":"25006","message":"` + strings.Repeat("x", maxErrorBody) + `"}`
	for name, resp := range map[string]*http.Response{
		"another database error": upstreamResponse(409, "application/json", `{"code":"23505","message":"dup"}`),
		"a success":              upstreamResponse(200, "application/json", `{"code":"25006"}`),
		"not json":               upstreamResponse(405, "text/plain", postgrestReadOnly),
		"a body too large":       upstreamResponse(405, "application/json", long),
		"an unparsable body":     upstreamResponse(500, "application/json", `{"code":`),
	} {
		want := readBodyOf(t, resp)
		status := resp.StatusCode
		if err := RewriteResponse(resp); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if resp.StatusCode != status {
			t.Errorf("%s: status changed to %d", name, resp.StatusCode)
		}
		if got := readBodyOf(t, resp); got != want {
			t.Errorf("%s: body changed", name)
		}
	}
}

// readBodyOf reads a body and puts it back, so the response can be read again.
func readBodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	body := readBody(t, resp)
	resp.Body = io.NopCloser(strings.NewReader(body))
	return body
}

func TestIsErrorFindsTheSQLStateInAWrappedError(t *testing.T) {
	pg := &pgconn.PgError{Code: "25006"}
	if !IsError(fmt.Errorf("insert: %w", pg)) {
		t.Error("a wrapped 25006 was not recognised")
	}
	if IsError(&pgconn.PgError{Code: "23505"}) || IsError(errors.New("25006")) || IsError(nil) {
		t.Error("something other than a 25006 was recognised")
	}
}

// PostgREST runs every GET and HEAD in a read-only transaction of its own, so a function that
// writes, called with GET, is refused with 25006 on any project. That is the caller's mistake, not
// the plan limit, and its answer must go on as PostgREST gave it.
func TestAReadRequestRefusedAsReadOnlyGoesOnUnchanged(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		resp := upstreamResponse(http.StatusMethodNotAllowed, "application/json", postgrestReadOnly)
		resp.Request = httptest.NewRequest(method, "/rpc/writes_a_row", nil)
		if err := RewriteResponse(resp); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: status = %d, want PostgREST's own 405", method, resp.StatusCode)
		}
	}
}

// failingCloser is an upstream body that reads fine and cannot be closed.
type failingCloser struct{ io.Reader }

func (failingCloser) Close() error { return errors.New("close failed") }

// An upstream body that will not close is an upstream failure, not a refusal sent over a leaked body.
func TestAnUpstreamBodyThatWillNotCloseIsReportedAsAFailure(t *testing.T) {
	resp := upstreamResponse(http.StatusMethodNotAllowed, "application/json", postgrestReadOnly)
	resp.Request = httptest.NewRequest(http.MethodPost, "/notes", nil)
	resp.Body = failingCloser{Reader: resp.Body}
	if err := RewriteResponse(resp); err == nil || err.Error() != "close failed" {
		t.Fatalf("err = %v, want the close failure", err)
	}
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want the upstream's own 405 left in place", resp.StatusCode)
	}
}
