package appmcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

// upFunc is a scripted mcpserver.Upstream.
type upFunc func(req mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error)

func (f upFunc) Do(_ context.Context, req mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
	return f(req)
}

// answerWith is an upstream that always answers with the status and body.
func answerWith(status int, body string) upFunc {
	return func(mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
		return mcpserver.UpstreamResponse{Status: status, Body: []byte(body)}, nil
	}
}

// failWith is an upstream whose every call fails with err.
func failWith(err error) upFunc {
	return func(mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
		return mcpserver.UpstreamResponse{}, err
	}
}

// intercept answers the paths it is given and sends every other call to base.
func intercept(base mcpserver.Upstream, answers map[string]mcpserver.UpstreamResponse) upFunc {
	return func(req mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
		if resp, ok := answers[req.Path]; ok {
			return resp, nil
		}
		return base.Do(context.Background(), req)
	}
}

func parseManifest(t *testing.T) Manifest {
	t.Helper()
	var mf Manifest
	if err := json.Unmarshal([]byte(testManifest), &mf); err != nil {
		t.Fatal(err)
	}
	return mf
}

func modelNamed(t *testing.T, name string) Model {
	t.Helper()
	for _, m := range parseManifest(t).Models {
		if m.Model == name {
			return m
		}
	}
	t.Fatalf("no model %s", name)
	return Model{}
}

// toolsOver is a tool set whose data calls go to up.
func toolsOver(up mcpserver.Upstream) toolSet {
	return toolSet{
		gw: gatewayClient{verify: up, data: up}, audit: &recordingAuditor{}, clock: time.Now, limits: newCallLimits(), caps: DefaultLimits(),
	}
}

var testCaller = mcpserver.Caller{Identity: mcpserver.Identity{Sub: "u1", Token: "tok-u1", Project: mcpserver.Project{Tenant: testTenant, Gateway: "http://gw.test"}}}

func raw(s string) json.RawMessage { return json.RawMessage(s) }

func TestParseArgsRefusesANonObject(t *testing.T) {
	if _, err := parseArgs(raw(`[1,2]`)); err == nil || !strings.Contains(err.Error(), "JSON object") {
		t.Fatalf("err = %v, want the arguments must be a JSON object", err)
	}
	if a, err := parseArgs(raw(` null `)); err != nil || len(a) != 0 {
		t.Fatalf("null = %v, %v, want an empty object", a, err)
	}
}

func TestScalarReadsStringsAndNumbersAndRefusesTheRest(t *testing.T) {
	a := toolArgs{"s": raw(`"abc"`), "n": raw(` 42 `), "blank": raw(`"  "`), "b": raw(`true`), "bad": raw(`{`)}
	if got, err := a.scalar("s"); err != nil || got != "abc" {
		t.Fatalf("string = %q, %v", got, err)
	}
	if got, err := a.scalar("n"); err != nil || got != "42" {
		t.Fatalf("number = %q, %v", got, err)
	}
	for name, want := range map[string]string{
		"missing": "missing is required", "blank": "blank must not be empty", "b": "b must be a string or a number", "bad": "bad is not valid JSON",
	} {
		if _, err := a.scalar(name); err == nil || err.Error() != want {
			t.Errorf("scalar(%s) err = %v, want %q", name, err, want)
		}
	}
}

func TestDecodeNamesTheArgumentWithTheWrongType(t *testing.T) {
	a := toolArgs{"limit": raw(`"ten"`), "broken": raw(`{`)}
	var n int
	if err := a.decode("limit", &n); err == nil || !strings.Contains(err.Error(), "limit has the wrong type: expected int, got string") {
		t.Fatalf("err = %v", err)
	}
	// A syntax error is not a type error, so its own text is used.
	if err := a.decode("broken", &n); err == nil || !strings.Contains(err.Error(), "broken has the wrong type") || strings.Contains(err.Error(), "expected int") {
		t.Fatalf("err = %v", err)
	}
	if err := a.decode("absent", &n); err != nil {
		t.Fatalf("an absent argument is fine, got %v", err)
	}
}

func TestOnlyListsTheAllowedArgumentsSorted(t *testing.T) {
	err := toolArgs{"zzz": raw(`1`)}.only("b", "a")
	if err == nil || err.Error() != `unknown argument "zzz" (arguments: a, b)` {
		t.Fatalf("err = %v", err)
	}
}

func TestKeyValuesRefusesAModelWithNoKey(t *testing.T) {
	_, err := keyValues(Model{Model: "Keyless"}, toolArgs{})
	if err == nil || !strings.Contains(err.Error(), "has no key") {
		t.Fatalf("err = %v", err)
	}
	if _, err := keyValues(modelNamed(t, "Task"), toolArgs{}); err == nil || err.Error() != "id is required" {
		t.Fatalf("a missing key column must be named, got %v", err)
	}
}

func TestCheckEnumRefusesUnreadableAndOutOfRangeValues(t *testing.T) {
	f := Field{Name: "status", Enum: []any{"open", "done"}}
	if err := checkEnum(f, raw(`{`)); err == nil || err.Error() != "status is not valid JSON" {
		t.Fatalf("err = %v", err)
	}
	if err := checkEnum(f, raw(`"gone"`)); err == nil || !strings.Contains(err.Error(), "status must be one of") {
		t.Fatalf("err = %v", err)
	}
	if err := checkEnum(f, raw(`"done"`)); err != nil {
		t.Fatalf("an allowed value was refused: %v", err)
	}
	if err := checkEnum(Field{Name: "any"}, raw(`{`)); err != nil {
		t.Fatalf("a field with no enum takes anything, got %v", err)
	}
}

func TestWriteBodyChecksEveryFieldBeforeSending(t *testing.T) {
	task := modelNamed(t, "Task")
	if _, err := writeBody(task.UpdateFields(), toolArgs{"status": raw(`"nope"`)}, false); err == nil {
		t.Fatal("an out-of-enum value was passed on")
	}
	if _, err := writeBody(task.CreateFields(), toolArgs{"points": raw(`1`)}, true); err == nil || !strings.Contains(err.Error(), "missing required fields: title") {
		t.Fatalf("err = %v", err)
	}
	if _, err := writeBody(task.UpdateFields(), toolArgs{}, false); err == nil || !strings.Contains(err.Error(), "at least one field") {
		t.Fatalf("err = %v", err)
	}
}

func TestJSONTypeMapsPostgresTypes(t *testing.T) {
	for in, want := range map[string]string{
		"text[]": "array", "_int4": "array", "bigint": "integer", "numeric": "number", "double precision": "number",
		"Boolean": "boolean", "jsonb": "", "uuid": "string", " TEXT ": "string",
	} {
		if got := jsonType(in); got != want {
			t.Errorf("jsonType(%q) = %q, want %q", in, got, want)
		}
	}
	if _, has := fieldSchema(Field{Type: "jsonb"})["type"]; has {
		t.Error("a json field takes any value, so it has no type")
	}
}

func TestModelFieldLookup(t *testing.T) {
	task := modelNamed(t, "Task")
	if f, ok := task.Field("title"); !ok || f.Name != "title" {
		t.Fatalf("title = %+v, %v", f, ok)
	}
	if f, ok := task.Field("nope"); ok || f.Name != "" {
		t.Fatalf("an unexposed field was found: %+v", f)
	}
}

func TestOriginsSourceIgnoresAnUnreadableAnswerAndDoesNotKeepIt(t *testing.T) {
	calls := 0
	src := OriginsSource(upFunc(func(mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
		calls++
		return mcpserver.UpstreamResponse{Status: 200, Body: []byte(`not json`)}, nil
	}), time.Now)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	for range 2 {
		if got := src(r, testTenant, "http://gw.test"); got != "" {
			t.Fatalf("hosts = %q, want none for an unreadable answer", got)
		}
	}
	if calls != 2 {
		t.Fatalf("%d calls, want the gateway asked each time because nothing was kept", calls)
	}
}

func TestVerifyMapsEachGatewayAnswer(t *testing.T) {
	id := mcpserver.Identity{Sub: "u1", Token: "tok-u1", Project: mcpserver.Project{Gateway: "http://gw.test"}}
	cases := []struct {
		name string
		up   upFunc
		want error
	}{
		{"unauthorised", answerWith(401, ``), mcpserver.ErrTokenRefused},
		{"off", answerWith(404, `{"error":"app_mcp_off"}`), ErrAppMCPOff},
		{"not found for another reason", answerWith(404, `{"error":"other"}`), mcpserver.ErrGatewayUnavailable},
		{"server error", answerWith(500, ``), mcpserver.ErrGatewayUnavailable},
		{"unreadable answer", answerWith(200, `nope`), mcpserver.ErrGatewayUnavailable},
		{"a different subject", answerWith(200, `{"sub":"u2"}`), mcpserver.ErrTokenRefused},
		{"paused", failWith(mcpserver.ErrProjectPaused), mcpserver.ErrProjectPaused},
		{"unreachable", failWith(mcpserver.ErrGatewayUnreachable), mcpserver.ErrGatewayUnreachable},
		{"transport failure", failWith(errors.New("boom tok-u1")), mcpserver.ErrGatewayUnavailable},
	}
	for _, tc := range cases {
		_, err := gatewayClient{verify: tc.up}.Verify(t.Context(), id)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "tok-u1") {
			t.Errorf("%s: the token leaked into %q", tc.name, err)
		}
	}
}

func TestVerifyTakesTheClientIDTheGatewayNamed(t *testing.T) {
	id := mcpserver.Identity{Sub: "u1", ClientID: "from-token"}
	c, err := gatewayClient{verify: answerWith(200, `{"sub":"u1","client_id":"from-gateway"}`)}.Verify(t.Context(), id)
	if err != nil || c.ClientID != "from-gateway" || !c.Perms.Read || c.Perms.Write {
		t.Fatalf("caller = %+v, %v; want the gateway's client and read only", c, err)
	}
}

func TestManifestMapsEachGatewayAnswer(t *testing.T) {
	cases := []struct {
		name string
		up   upFunc
		want error
	}{
		{"off", answerWith(404, `{"error":"app_mcp_off"}`), ErrAppMCPOff},
		{"unauthorised", answerWith(401, ``), mcpserver.ErrTokenRefused},
		{"other status", answerWith(502, ``), mcpserver.ErrGatewayUnavailable},
		{"unreadable", answerWith(200, `nope`), mcpserver.ErrGatewayUnavailable},
		{"paused", failWith(mcpserver.ErrProjectPaused), mcpserver.ErrProjectPaused},
	}
	for _, tc := range cases {
		if _, err := (gatewayClient{data: tc.up}).manifest(t.Context(), testCaller); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestRestNamesANonPublicSchemaInTheProfileHeader(t *testing.T) {
	var seen mcpserver.UpstreamRequest
	up := upFunc(func(req mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
		seen = req
		return mcpserver.UpstreamResponse{Status: 200, Body: []byte(`[]`)}, nil
	})
	gw := gatewayClient{data: up}
	m := Model{Table: "page", Schema: "cms"}
	if _, err := gw.rest(t.Context(), testCaller, m, restCall{method: http.MethodGet}); err != nil || seen.Header.Get("Accept-Profile") != "cms" {
		t.Fatalf("read header = %v, %v", seen.Header, err)
	}
	if _, err := gw.rest(t.Context(), testCaller, m, restCall{method: http.MethodPost, header: http.Header{"Prefer": {"x"}}}); err != nil ||
		seen.Header.Get("Content-Profile") != "cms" || seen.Header.Get("Prefer") != "x" {
		t.Fatalf("write header = %v, %v", seen.Header, err)
	}
	if _, err := gw.rest(t.Context(), testCaller, m, restCall{method: http.MethodPost, fn: "publish", query: url.Values{"a": {"b"}}}); err != nil ||
		seen.Path != "/rest/v1/rpc/publish?a=b" || seen.Header.Get("Content-Profile") != "" {
		t.Fatalf("a function call is not in the table's schema: %q %v %v", seen.Path, seen.Header, err)
	}
}

func TestSendRedactsTheTokenAndKeepsGatewayDownErrors(t *testing.T) {
	_, err := gatewayClient{data: failWith(errors.New("dial failed for tok-u1"))}.send(t.Context(), testCaller, http.MethodGet, "/x", nil, nil)
	if err == nil || strings.Contains(err.Error(), "tok-u1") {
		t.Fatalf("err = %v, want the token redacted", err)
	}
	_, err = gatewayClient{data: failWith(mcpserver.ErrProjectPaused)}.send(t.Context(), testCaller, http.MethodGet, "/x", nil, nil)
	if !errors.Is(err, mcpserver.ErrProjectPaused) {
		t.Fatalf("err = %v, want the paused error as it is", err)
	}
}

func TestRefusalWordsEachCodeAndTheFieldItNames(t *testing.T) {
	resp := func(status int, body string) mcpserver.UpstreamResponse {
		return mcpserver.UpstreamResponse{Status: status, Body: []byte(body), Header: http.Header{}}
	}
	if e := refusal(resp(400, `{"error":"invalid_body","column":"title"}`), "tok-x"); !strings.Contains(e.Msg, `(field "title")`) || !strings.Contains(e.Msg, "[invalid_body]") {
		t.Errorf("msg = %q", e.Msg)
	}
	if e := refusal(resp(400, `{"error":"not_exposed"}`), "tok-x"); strings.Contains(e.Msg, "field") || e.Status != 400 {
		t.Errorf("msg = %q", e.Msg)
	}
	if e := refusal(resp(500, `{"error":"unlisted tok"}`), "tok"); strings.Contains(e.Msg, "tok") || !strings.Contains(e.Msg, "500") {
		t.Errorf("an unlisted code falls back to the status and body: %q", e.Msg)
	}
	scope := resp(403, ``)
	scope.Header.Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
	if e := refusal(scope, "tok-x"); !strings.Contains(e.Msg, "mcp:write") {
		t.Errorf("msg = %q", e.Msg)
	}
}

func TestResultOfCountsOnlyGatewayRefusalsAsDenied(t *testing.T) {
	for err, want := range map[error]string{
		&gatewayError{Status: 401}: mcpserver.ResultDenied,
		&gatewayError{Status: 403}: mcpserver.ResultDenied,
		&gatewayError{Status: 500}: mcpserver.ResultError,
		errors.New("plain"):        mcpserver.ResultError,
	} {
		if got := resultOf(err); got != want {
			t.Errorf("resultOf(%v) = %q, want %q", err, got, want)
		}
	}
}

func TestInvokeTurnsAPanicIntoAnAuditedToolError(t *testing.T) {
	ts := toolsOver(answerWith(200, `[]`))
	rec := ts.audit.(*recordingAuditor)
	spec := toolSpec{name: "boom", run: func(context.Context, toolArgs) (any, error) { panic("secret detail") }}
	res := ts.invoke(t.Context(), testCaller, spec, nil)
	if !res.IsError || !strings.Contains(textOf(res), "internal error in boom") || strings.Contains(textOf(res), "secret detail") {
		t.Fatalf("result = %q", textOf(res))
	}
	if got := rec.all(); len(got) != 1 || got[0].Result != mcpserver.ResultError {
		t.Fatalf("audit = %+v", got)
	}
}

func TestInvokeRefusesNonObjectArgumentsAndUnencodableResults(t *testing.T) {
	ts := toolsOver(answerWith(200, `[]`))
	ok := toolSpec{name: "t", run: func(context.Context, toolArgs) (any, error) { return map[string]any{"a": 1}, nil }}
	if res := ts.invoke(t.Context(), testCaller, ok, raw(`"text"`)); !res.IsError || !strings.Contains(textOf(res), "JSON object") {
		t.Fatalf("result = %q", textOf(res))
	}
	bad := toolSpec{name: "t", run: func(context.Context, toolArgs) (any, error) { return func() {}, nil }}
	if res := ts.invoke(t.Context(), testCaller, bad, nil); !res.IsError || !strings.Contains(textOf(res), "encode the result") {
		t.Fatalf("result = %q", textOf(res))
	}
}

// rows answers every data call with the status and body, and records the last request.
func rows(status int, body string) (mcpserver.Upstream, *mcpserver.UpstreamRequest) {
	var last mcpserver.UpstreamRequest
	return upFunc(func(req mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
		last = req
		return mcpserver.UpstreamResponse{Status: status, Body: []byte(body), Header: http.Header{}}, nil
	}), &last
}

func runTool(t *testing.T, up mcpserver.Upstream, spec func(toolSet, mcpserver.Caller, Model) toolSpec, m Model, args string) (any, error) {
	t.Helper()
	ts := toolsOver(up)
	a, err := parseArgs(raw(args))
	if err != nil {
		t.Fatal(err)
	}
	return spec(ts, testCaller, m).run(t.Context(), a)
}

func TestToolsRefuseBadArgumentsBeforeAnyCall(t *testing.T) {
	task, page := modelNamed(t, "Task"), modelNamed(t, "Page")
	up, last := rows(200, `[]`)
	cases := []struct {
		name string
		spec func(toolSet, mcpserver.Caller, Model) toolSpec
		m    Model
		args string
		want string
	}{
		{"list wrong type", listSpec, task, `{"limit":"ten"}`, "limit has the wrong type"},
		{"get unknown argument", getSpec, task, `{"id":"1","extra":1}`, "unknown argument"},
		{"get without key", getSpec, Model{Model: "K", Table: "k"}, `{}`, "has no key"},
		{"delete unknown argument", deleteSpec, task, `{"id":"1","confirm":true,"extra":1}`, "unknown argument"},
		{"delete confirm wrong type", deleteSpec, task, `{"id":"1","confirm":"yes"}`, "confirm has the wrong type"},
		{"delete not confirmed", deleteSpec, task, `{"id":"1"}`, "confirm: true"},
		{"publish unknown argument", publishSpec, page, `{"id":"1","extra":1}`, "unknown argument"},
		{"publish without key", publishSpec, page, `{}`, "id is required"},
		{"publish locales wrong type", publishSpec, page, `{"id":"1","locales":"en"}`, "locales has the wrong type"},
	}
	for _, tc := range cases {
		if _, err := runTool(t, up, tc.spec, tc.m, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if last.Path != "" {
		t.Fatalf("a call reached the gateway for bad arguments: %+v", last)
	}
}

func TestToolsReportWhatTheGatewayAnsweredWrong(t *testing.T) {
	task, page := modelNamed(t, "Task"), modelNamed(t, "Page")
	cases := []struct {
		name   string
		status int
		body   string
		spec   func(toolSet, mcpserver.Caller, Model) toolSpec
		m      Model
		args   string
		want   string
	}{
		{"list answer not JSON", 200, `nope`, listSpec, task, `{}`, "not a list of rows"},
		{"list refused", 403, `{"error":"not_exposed"}`, listSpec, task, `{}`, "not exposed"},
		{"get answer not rows", 200, `{"a":1}`, getSpec, task, `{"id":"1"}`, "not a list of rows"},
		{"get no row", 200, `[]`, getSpec, task, `{"id":"1"}`, "no record matched"},
		{"get many rows", 200, `[{},{}]`, getSpec, task, `{"id":"1"}`, "expected one record and the gateway sent 2"},
		{"get refused", 403, `{"error":"invalid_query"}`, getSpec, task, `{"id":"1"}`, "did not accept the query"},
		{"create refused", 400, `{"error":"invalid_body"}`, createSpec, task, `{"title":"x"}`, "did not accept the request body"},
		{"create sends nothing back", 201, ``, createSpec, task, `{"title":"x"}`, "did not send back the record"},
		{"create empty list back", 201, `[]`, createSpec, task, `{"title":"x"}`, "did not send back the record"},
		{"publish refused", 403, `{"error":"not_exposed"}`, publishSpec, page, `{"id":"1"}`, "not exposed"},
	}
	for _, tc := range cases {
		up, _ := rows(tc.status, tc.body)
		if _, err := runTool(t, up, tc.spec, tc.m, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestPublishKeepsANonJSONAnswerOutOfTheResult(t *testing.T) {
	up, last := rows(200, `ok`)
	out, err := runTool(t, up, publishSpec, modelNamed(t, "Page"), `{"id":"p1","locales":["en"]}`)
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if _, has := m["result"]; has || m["note"] != "Done: published p1." {
		t.Fatalf("out = %v", m)
	}
	if !strings.Contains(string(last.Body), `"locales":["en"]`) || !strings.Contains(string(last.Body), `"record_id":"p1"`) {
		t.Fatalf("body = %s", last.Body)
	}
}

func TestHandlerRequiresItsDependencies(t *testing.T) {
	if _, err := Handler(Deps{}); err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("err = %v", err)
	}
}

type badTenancy struct{}

func (badTenancy) Project(*http.Request) (mcpserver.Project, error) {
	return mcpserver.Project{}, errors.New("no such project")
}

func TestAnUnknownProjectIsABadRequestOnBothRoutes(t *testing.T) {
	up := answerWith(200, `{}`)
	h, err := Handler(Deps{Tenancy: badTenancy{}, Verify: up, Data: up, Audit: &recordingAuditor{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{Path, MetadataPath} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "bad_tenant") {
			t.Errorf("%s = %d %s, want 400 bad_tenant", path, rec.Code, rec.Body)
		}
	}
}

func TestAdmittedRefusesARequestWithNoVerifiedIdentity(t *testing.T) {
	e := &endpoint{}
	noIdentity := func(context.Context, string, *http.Request) (*auth.TokenInfo, error) {
		return &auth.TokenInfo{Expiration: time.Now().Add(time.Hour), Extra: map[string]any{}}, nil
	}
	req := httptest.NewRequest(http.MethodPost, Path, nil)
	req.Header.Set("Authorization", "Bearer anything")
	rec := httptest.NewRecorder()
	auth.RequireBearerToken(noIdentity, nil)(http.HandlerFunc(e.admitted)).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "unauthenticated") {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
}

func TestServerForBuildsNothingForAnUnservedRequest(t *testing.T) {
	if s := (&endpoint{}).serverFor(httptest.NewRequest(http.MethodPost, Path, nil)); s != nil {
		t.Fatal("a request that was not admitted got a server")
	}
}

func TestWriteRefusalSaysWhyForEachKindOfFailure(t *testing.T) {
	p := mcpserver.Project{Origin: testOrigin}
	cases := map[string]struct {
		err  error
		code int
		text string
	}{
		"refused":     {mcpserver.ErrTokenRefused, 401, "invalid_token"},
		"paused":      {mcpserver.ErrProjectPaused, 503, "project_paused"},
		"unreachable": {mcpserver.ErrGatewayUnreachable, 503, "gateway_unreachable"},
		"other":       {errors.New("x"), 503, "gateway_unavailable"},
	}
	for name, tc := range cases {
		rec := httptest.NewRecorder()
		writeRefusal(rec, p, tc.err)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.text) {
			t.Errorf("%s = %d %s, want %d %s", name, rec.Code, rec.Body, tc.code, tc.text)
		}
		if challenge := rec.Header().Get("WWW-Authenticate"); (name == "refused") != (challenge != "") {
			t.Errorf("%s: challenge = %q", name, challenge)
		}
	}
}

func TestClientIPComesFromTheLastValidForwardedEntryElseTheConnection(t *testing.T) {
	cases := []struct {
		xff, remote, want string
	}{
		{"1.1.1.1, 9.9.9.9", "10.0.0.1:5", "9.9.9.9"},
		{"1.1.1.1, junk", "10.0.0.1:5", "1.1.1.1"},
		{"", "10.0.0.1:5", "10.0.0.1"},
		{"", "[::1]:5", "::1"},
		{"", "no-port", ""},
		{"", "host.example:5", ""},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tc.remote
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		if got := clientIPOf(r); got != tc.want {
			t.Errorf("clientIPOf(xff=%q, remote=%q) = %q, want %q", tc.xff, tc.remote, got, tc.want)
		}
	}
}

func TestACachedManifestIsNotAskedForAgain(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connect(t, token(t, "u1", nil))
	_ = toolNames(t, cs)
	_ = toolNames(t, cs)
	if n := len(r.gw.seen("/app-mcp/models")); n != 1 {
		t.Fatalf("%d manifest calls for two tool lists, want 1", n)
	}
}

func TestAProjectWhoseModelsAnswerIsOffIsServedNoTools(t *testing.T) {
	r := newRig(t, func(d *Deps) {
		d.Data = intercept(d.Data, map[string]mcpserver.UpstreamResponse{
			modelsPath: {Status: 404, Body: []byte(`{"error":"app_mcp_off"}`)},
		})
	})
	cs := r.connect(t, token(t, "u1", nil))
	if tools := toolNames(t, cs); len(tools) != 0 {
		t.Fatalf("tools = %v, want none while the app MCP is off", tools)
	}
}

func TestTheModelsAnswerFailingRefusesTheRequest(t *testing.T) {
	r := newRig(t, func(d *Deps) {
		d.Data = intercept(d.Data, map[string]mcpserver.UpstreamResponse{modelsPath: {Status: 500}})
	})
	if _, err := r.connectErr(token(t, "u1", nil)); err == nil {
		t.Fatal("connected although the models could not be read")
	}
}

func TestRateWindowSweepsKeysWithNoRecentCall(t *testing.T) {
	w := newRateWindow()
	now := time.Now()
	for i := range sweepAt {
		w.calls[strings.Repeat("x", i+1)] = []time.Time{now.Add(-2 * time.Minute)}
	}
	w.calls["live"] = []time.Time{now.Add(-10 * time.Second)}
	if !w.allow("new", now, 5) {
		t.Fatal("a call within the rate was refused")
	}
	if len(w.calls) != 2 {
		t.Fatalf("%d keys after the sweep, want only the live one and the new one", len(w.calls))
	}
	if got := len(w.calls["live"]); got != 1 {
		t.Fatalf("the live key lost its call: %d", got)
	}
}

func TestRateWindowWithNoMaximumAllowsEverything(t *testing.T) {
	w := newRateWindow()
	for range 1000 {
		if !w.allow("k", time.Now(), 0) {
			t.Fatal("refused with no limit set")
		}
	}
	if len(w.calls) != 0 {
		t.Fatal("an unlimited window recorded calls")
	}
}

func TestOnlyFreshCallsCountAgainstTheRate(t *testing.T) {
	w := newRateWindow()
	now := time.Now()
	first, second, third := w.allow("k", now, 2), w.allow("k", now, 2), w.allow("k", now, 2)
	if !first || !second || third {
		t.Fatalf("calls 1 to 3 in a minute = %v %v %v, want the third refused", first, second, third)
	}
	if !w.allow("k", now.Add(2*time.Minute), 2) {
		t.Fatal("calls older than a minute must not count")
	}
}

func TestAKeyExchangeThatFailsOrAnswersBadlyIsNotATokenRefusal(t *testing.T) {
	id := keyIdentity(testOrigin)
	cases := map[string]upFunc{
		"transport failure": failWith(errors.New("dial failed for " + goodAPIKey)),
		"paused":            failWith(mcpserver.ErrProjectPaused),
		"no token":          answerWith(200, `{"expires_in":300}`),
		"unreadable":        answerWith(200, `nope`),
		"server error":      answerWith(500, ``),
	}
	for name, up := range cases {
		_, err := newKeyExchanger(up, time.Now).exchange(t.Context(), id, goodAPIKey)
		if err == nil || errors.Is(err, mcpserver.ErrTokenRefused) {
			t.Errorf("%s: err = %v, want a failure that is not a refusal of the key", name, err)
		}
		if err != nil && strings.Contains(err.Error(), goodAPIKey) {
			t.Errorf("%s: the key leaked into %q", name, err)
		}
	}
}
