package txwrite

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// failingPool fails the test if anything asks it for a connection: "no SQL sent".
type failingPool struct{ t *testing.T }

func (p failingPool) Acquire(context.Context) (*pgxpool.Conn, error) {
	p.t.Helper()
	p.t.Error("a connection was acquired, so SQL could have been sent")
	return nil, errors.New("must not be called")
}

func readCall() ReadCall {
	return ReadCall{
		Identity: Identity{Claims: map[string]any{"role": AppRole, "sub": "u1"}},
		Function: pgx.Identifier{"supatype_mcp", "f"},
	}
}

// T4: a managed server with no project ref resolves its project per request, and holds one pool for
// the process, so the path refuses and sends no SQL.
func TestT4ManagedServerWithoutARefRefuses(t *testing.T) {
	ex := New(Config{Pool: failingPool{t}, Managed: true})
	_, err := ex.Read(context.Background(), readCall())
	assertAnswer(t, err, http.StatusServiceUnavailable, CodeUnavailable)
}

func TestNoPoolMeansUnavailable(t *testing.T) {
	_, err := New(Config{}).Read(context.Background(), readCall())
	assertAnswer(t, err, http.StatusServiceUnavailable, CodeUnavailable)
	if (*Executor)(nil).Available() == nil {
		t.Fatal("a nil executor is unavailable")
	}
}

func TestManagedServerWithARefIsAvailable(t *testing.T) {
	if err := New(Config{Pool: failingPool{t}, Managed: true, ProjectRef: "abc"}).Available(); err != nil {
		t.Fatalf("a single-project managed server has its pool: %v", err)
	}
}

func TestBeginRefusesAnyRoleButTheAppRole(t *testing.T) {
	ex := New(Config{Pool: failingPool{t}})
	for _, role := range []any{"service_role", "anon", "", nil} {
		_, err := ex.Begin(context.Background(), Identity{Claims: map[string]any{"role": role}}, BeginOptions{})
		assertAnswer(t, err, http.StatusForbidden, CodeForbidden)
	}
}

func assertAnswer(t *testing.T, err error, status int, code string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("want *Error %d %s, got %v", status, code, err)
	}
	if e.Status != status || e.Code != code {
		t.Fatalf("got %d %s, want %d %s", e.Status, e.Code, status, code)
	}
}

// T22: no answer carries a detail, a hint or SQL, because a unique violation's detail prints the
// conflicting value.
func TestT22AnswersNeverCarryDetailHintOrSQL(t *testing.T) {
	pg := &pgconn.PgError{
		Code: "23505", Message: "duplicate key value violates unique constraint \"u\"",
		Detail: "Key (email)=(bob@example.com) already exists.", Hint: "secret hint",
		ConstraintName: "u", Where: "SQL statement \"INSERT INTO t\"", InternalQuery: "INSERT INTO t",
	}
	for name, e := range map[string]*Error{
		"write conflict": mapError(pg, "k1", "", mapWrite),
		"read tool":      mapError(pg, "", "", mapRead),
	} {
		blob := e.Error() + e.Message + e.Constraint + e.Key
		for _, leak := range []string{"bob@example.com", "secret hint", "INSERT INTO", "Key (email)"} {
			if strings.Contains(blob, leak) {
				t.Errorf("%s leaks %q: %+v", name, leak, e)
			}
		}
	}
}

func TestErrorMappingTable(t *testing.T) {
	pg := func(code, constraint string) error {
		return &pgconn.PgError{Code: code, Message: "m", ConstraintName: constraint}
	}
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"serialization", pg("40001", ""), 503, CodeBusy},
		{"too many connections for the login", pg("53300", ""), 503, CodeBusy},
		{"deadlock", pg("40P01", ""), 503, CodeBusy},
		{"lock not available", pg("55P03", ""), 503, CodeBusy},
		{"statement timeout", pg("57014", ""), 504, CodeTimeout},
		{"budget spent", context.DeadlineExceeded, 504, CodeTimeout},
		{"upsert key", pg("23505", "t_key"), 409, CodeConflict},
		{"other unique", pg("23505", "other"), 409, CodeConflict},
		{"foreign key", pg("23503", "fk"), 409, CodeConflict},
		{"rls or grant", pg("42501", ""), 403, CodeForbidden},
		{"not null", pg("23502", ""), 400, CodeInvalidRecord},
		{"check", pg("23514", ""), 400, CodeInvalidRecord},
		{"bad text", pg("22P02", ""), 400, CodeInvalidRecord},
		{"unclassified", pg("XX000", ""), 500, CodeInternal},
		{"not a database error", errors.New("boom"), 500, CodeInternal},
	}
	for _, c := range cases {
		e := MapError(c.err, "k", "t_key")
		if e.Status != c.status || e.Code != c.code {
			t.Errorf("%s: got %d %s, want %d %s", c.name, e.Status, e.Code, c.status, c.code)
		}
	}
	if e := MapError(pg("23505", "t_key"), "k", "t_key"); e.Constraint != "" || e.Key != "k" {
		t.Errorf("a conflict on the upsert key names the key only: %+v", e)
	}
	if e := MapError(pg("23505", "other"), "k", "t_key"); e.Constraint != "other" {
		t.Errorf("a conflict on another constraint names it: %+v", e)
	}
	if e := MapError(pg("55P03", ""), "k", ""); e.RetryAfter != 1 {
		t.Errorf("busy carries Retry-After 1: %+v", e)
	}
	if e := mapError(pg("25006", ""), "", "", mapRead); e.Status != 400 || e.Code != CodeToolFailed || e.Message != "m" {
		t.Errorf("a SQL tool database error is tool_failed with the primary message: %+v", e)
	}
	if e := mapError(pg("57014", ""), "", "", mapRead); e.Status != 504 {
		t.Errorf("a SQL tool timeout is 504: %+v", e)
	}
}

// R7.1 at the statement level: a hostile value is a parameter, never part of the SQL text.
func TestR71HostileArgumentIsAParameterNotSQL(t *testing.T) {
	hostile := `"'; drop table public.task; --"`
	call := readCall()
	call.Args = []Arg{{Value: []byte(hostile), Type: "text"}}
	sql, args, err := readStatement(call)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sql, "drop") || strings.Contains(sql, "task") {
		t.Fatalf("the value reached the SQL text: %s", sql)
	}
	want := "DECLARE supatype_mcp_c NO SCROLL CURSOR FOR SELECT \"supatype_mcp\".\"f\"($1::text) LIMIT $2"
	if sql != want {
		t.Fatalf("sql = %q, want %q", sql, want)
	}
	if args[0] != "'; drop table public.task; --" {
		t.Fatalf("the value is sent as given: %#v", args[0])
	}
}

func TestReadStatementRefusesBadInput(t *testing.T) {
	cases := map[string]ReadCall{
		"unknown type":      {Function: pgx.Identifier{"s", "f"}, Args: []Arg{{Value: []byte(`"x"`), Type: "text; drop table t"}}},
		"not a uuid":        {Function: pgx.Identifier{"s", "f"}, Args: []Arg{{Value: []byte(`"not-a-uuid"`), Type: "uuid"}}},
		"fraction as int":   {Function: pgx.Identifier{"s", "f"}, Args: []Arg{{Value: []byte(`1.5`), Type: "integer"}}},
		"string as numeric": {Function: pgx.Identifier{"s", "f"}, Args: []Arg{{Value: []byte(`"1"`), Type: "numeric"}}},
		"number as text":    {Function: pgx.Identifier{"s", "f"}, Args: []Arg{{Value: []byte(`1`), Type: "text"}}},
		"no function":       {Function: pgx.Identifier{"f"}},
	}
	for name, call := range cases {
		if _, _, err := readStatement(call); err == nil {
			t.Errorf("%s: want a refusal", name)
		} else {
			assertAnswer(t, err, http.StatusBadRequest, CodeInvalidInput)
		}
	}
}

func TestSettingsFollowPostgRESTOrder(t *testing.T) {
	ex := New(Config{ExtraSearchPath: []string{"extensions"}})
	info := &connInfo{roleSettings: [][2]string{{"app.flag", "on"}}}
	got, err := ex.settings(Identity{Claims: map[string]any{"role": AppRole}, Schema: "app", ClientID: "c", RequestID: "r", Depth: 2, AfterPath: "p"},
		BeginOptions{Method: "GET", Path: "/rpc/f"}, info)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range got {
		names = append(names, s.name)
	}
	want := "search_path role app.flag request.jwt.claims request.method request.path request.headers request.cookies statement_timeout lock_timeout idle_in_transaction_session_timeout"
	if strings.Join(names, " ") != want {
		t.Fatalf("order = %v", names)
	}
	if got[0].value != "app, extensions" {
		t.Errorf("search_path = %q", got[0].value)
	}
	if h := got[6].value; !strings.Contains(h, `"x-supatype-hook-depth":"2"`) || !strings.Contains(h, `"x-supatype-after-path":"p"`) {
		t.Errorf("headers = %s", h)
	}
}

// L6: a RAISE EXCEPTION message the project's developer wrote reaches the agent as written, on purpose,
// and the detail and hint of the same RAISE do not.
func TestARaisedMessageIsPassedThroughAndItsDetailIsNot(t *testing.T) {
	e := mapError(&pgconn.PgError{Code: "P0001", Message: "the order is already refunded", Detail: "order 1234 for bob", Hint: "ask finance"}, "", "", mapRead)
	if e.Code != CodeToolFailed || e.Message != "the order is already refunded" {
		t.Fatalf("got %+v", e)
	}
	if blob := e.Error() + e.Message + e.Key + e.Field + e.Constraint + string(e.Body); strings.Contains(blob, "bob") || strings.Contains(blob, "finance") {
		t.Errorf("the answer carries the detail or the hint: %q", blob)
	}
}
