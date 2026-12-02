package appmcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

const (
	newProtocol = "2026-07-28"
	oldProtocol = "2025-11-25"
)

// answer is what the fake person says to a confirmation.
type answer struct {
	action  string
	confirm bool
}

var (
	yes    = answer{action: "accept", confirm: true}
	no     = answer{action: "decline"}
	cancel = answer{action: "cancel"}
)

// asked records what the client was asked.
type asked struct {
	n       atomic.Int32
	message atomic.Value
	schema  atomic.Value
}

func (a *asked) handler(say answer) func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
	return func(_ context.Context, req *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
		a.n.Add(1)
		a.message.Store(req.Params.Message)
		a.schema.Store(req.Params.RequestedSchema)
		res := &sdk.ElicitResult{Action: say.action}
		if say.action == "accept" {
			res.Content = map[string]any{"confirm": say.confirm}
		}
		return res, nil
	}
}

// clientOpts is how a test client is built: its protocol, whether it can answer a question, and
// whether the SDK answers for it. Manual leaves the retry to the test.
type clientOpts struct {
	version string
	handler func(context.Context, *sdk.ElicitRequest) (*sdk.ElicitResult, error)
	manual  bool
}

func (r *rig) connectAs(t *testing.T, tok string, o clientOpts) *sdk.ClientSession {
	t.Helper()
	tr := &sdk.StreamableClientTransport{
		Endpoint: r.srv.URL + "/mcp/v1", HTTPClient: &http.Client{Transport: bearer{token: tok, headers: r.kong}},
		DisableStandaloneSSE: true, MaxRetries: -1,
	}
	co := &sdk.ClientOptions{ElicitationHandler: o.handler}
	if o.manual {
		co.MultiRoundTrip = &sdk.MultiRoundTripOptions{Disabled: true}
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, co).Connect(t.Context(), tr, &sdk.ClientSessionOptions{ProtocolVersion: o.version})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// connectWho signs in as sub through client, which the gateway's verify answer must agree with.
func (r *rig) connectWho(t *testing.T, sub, client string, o clientOpts) *sdk.ClientSession {
	t.Helper()
	r.gw.verifyBody = `{"sub":"` + sub + `","email":"e","client_id":"` + client + `","scopes":["mcp:read","mcp:write"]}`
	return r.connectAs(t, token(t, sub, func(m jwt.MapClaims) { m["client_id"] = client }), o)
}

func deletes(r *rig) int {
	n := 0
	for _, q := range r.gw.seen("/rest/") {
		if q.Method == http.MethodDelete {
			n++
		}
	}
	return n
}

func deleteCall(cs *sdk.ClientSession, a args, p ...func(*sdk.CallToolParams)) (*sdk.CallToolResult, error) {
	params := &sdk.CallToolParams{Name: "task_delete", Arguments: a}
	for _, f := range p {
		f(params)
	}
	return cs.CallTool(context.Background(), params)
}

// pending asks a manual client to delete n1 and returns the question it was sent.
func pending(t *testing.T, cs *sdk.ClientSession, a args) *sdk.CallToolResult {
	t.Helper()
	res, err := deleteCall(cs, a)
	if err != nil || !res.NeedsInput() || res.RequestState == "" || res.InputRequests["confirm"] == nil {
		t.Fatalf("want an input request with a state, got %+v err %v", res, err)
	}
	return res
}

func withAnswer(state string, a answer) func(*sdk.CallToolParams) {
	return func(p *sdk.CallToolParams) {
		er := &sdk.ElicitResult{Action: a.action}
		if a.action == "accept" {
			er.Content = map[string]any{"confirm": a.confirm}
		}
		p.InputResponses = sdk.InputResponseMap{"confirm": er}
		p.RequestState = state
	}
}

func TestAnElicitingClientIsAskedThenTheDeleteRuns(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"n1"}]`
	q := &asked{}
	cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: newProtocol, handler: q.handler(yes)})

	res, err := deleteCall(cs, args{"id": "n1"})
	if err != nil || res.IsError {
		t.Fatalf("res %+v err %v", res, err)
	}
	structured(t, res)
	if q.n.Load() != 1 || q.message.Load() != "Delete Task n1?" {
		t.Errorf("asked %d times, message %v", q.n.Load(), q.message.Load())
	}
	raw, _ := q.schema.Load().(map[string]any)
	props, _ := raw["properties"].(map[string]any)
	if _, ok := props["confirm"].(map[string]any); !ok || props["confirm"].(map[string]any)["type"] != "boolean" {
		t.Errorf("the form schema = %v", raw)
	}
	if deletes(r) != 1 {
		t.Errorf("deletes = %d, want 1", deletes(r))
	}
}

func TestSayingNoOrCancellingDeletesNothingAndIsNotAnError(t *testing.T) {
	for name, say := range map[string]answer{"decline": no, "cancel": cancel, "accept with false": {action: "accept"}} {
		r := newRig(t, nil)
		r.gw.restBody = `[{"id":"n1"}]`
		cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: newProtocol, handler: (&asked{}).handler(say)})
		res, err := deleteCall(cs, args{"id": "n1"})
		if err != nil || res.IsError {
			t.Fatalf("%s: res %+v err %v", name, res, err)
		}
		if !strings.Contains(textOf(res), "The person said no") || deletes(r) != 0 {
			t.Errorf("%s: text %q, deletes %d", name, textOf(res), deletes(r))
		}
	}
}

func TestConfirmTrueSkipsTheQuestionOnEveryProtocol(t *testing.T) {
	for _, version := range []string{newProtocol, oldProtocol} {
		r := newRig(t, nil)
		r.gw.restBody = `[{"id":"n1"}]`
		q := &asked{}
		cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: version, handler: q.handler(no)})
		res, err := deleteCall(cs, args{"id": "n1", "confirm": true})
		if err != nil || res.IsError || q.n.Load() != 0 || deletes(r) != 1 {
			t.Errorf("%s: res %+v err %v asked %d deletes %d", version, res, err, q.n.Load(), deletes(r))
		}
	}
}

func TestAnOldProtocolOrNonElicitingClientStillNeedsConfirm(t *testing.T) {
	cases := map[string]clientOpts{
		"old protocol with elicitation":   {version: oldProtocol, handler: (&asked{}).handler(yes)},
		"new protocol, no elicitation":    {version: newProtocol},
		"old protocol, no elicitation":    {version: oldProtocol},
		"new protocol, manual, no elicit": {version: newProtocol, manual: true},
	}
	for name, o := range cases {
		r := newRig(t, nil)
		r.gw.restBody = `[{"id":"n1"}]`
		cs := r.connectAs(t, token(t, "u1", nil), o)
		res, err := deleteCall(cs, args{"id": "n1"})
		if err != nil || !res.IsError || res.NeedsInput() || !strings.Contains(textOf(res), "confirm: true") {
			t.Errorf("%s: res %+v err %v", name, res, err)
		}
		if deletes(r) != 0 {
			t.Errorf("%s: an unconfirmed delete reached the gateway", name)
		}
	}
}

func TestAConfirmationStateIsOnlyGoodForTheCallItWasIssuedFor(t *testing.T) {
	manual := clientOpts{version: newProtocol, handler: (&asked{}).handler(yes), manual: true}
	now := &atomic.Int64{}
	now.Store(time.Now().Unix())
	clock := func() time.Time { return time.Unix(now.Load(), 0) }
	r := newRig(t, func(d *Deps) { d.Clock = clock })
	r.gw.restBody = `[{"id":"n1"}]`
	u1 := r.connectWho(t, "u1", "client-1", manual)
	state := pending(t, u1, args{"id": "n1"}).RequestState

	cases := map[string]struct {
		cs    *sdk.ClientSession
		a     args
		state string
	}{
		"other arguments": {u1, args{"id": "n2"}, state},
		"other user":      {r.connectWho(t, "u2", "client-1", manual), args{"id": "n1"}, state},
		"other client":    {r.connectWho(t, "u1", "client-2", manual), args{"id": "n1"}, state},
		"altered state":   {u1, args{"id": "n1"}, state[:len(state)-2] + "AA"},
		"no state":        {u1, args{"id": "n1"}, ""},
		"state not a MAC": {u1, args{"id": "n1"}, "junk"},
	}
	for name, c := range cases {
		res, err := deleteCall(c.cs, c.a, withAnswer(c.state, yes))
		if err != nil || !res.IsError {
			t.Errorf("%s: want a refusal, got %+v err %v", name, res, err)
		}
	}
	if deletes(r) != 0 {
		t.Fatalf("a replayed state deleted %d times", deletes(r))
	}

	r.gw.verifyBody = `{"sub":"u1","email":"e","client_id":"client-1","scopes":["mcp:read","mcp:write"]}`
	now.Add(int64(confirmTTL/time.Second) + 1)
	if res, err := deleteCall(u1, args{"id": "n1"}, withAnswer(state, yes)); err != nil || !res.IsError || deletes(r) != 0 {
		t.Errorf("expired: res %+v err %v deletes %d", res, err, deletes(r))
	}

	now.Store(time.Now().Unix())
	fresh := pending(t, u1, args{"id": "n1"}).RequestState
	res, err := deleteCall(u1, args{"id": "n1"}, withAnswer(fresh, yes))
	if err != nil || res.IsError || deletes(r) != 1 {
		t.Errorf("the matching state must run once: res %+v err %v deletes %d", res, err, deletes(r))
	}
}

func TestTheQuestionDoesNotRunTheDeleteAndIsAudited(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"n1"}]`
	cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: newProtocol, handler: (&asked{}).handler(yes), manual: true})
	res := pending(t, cs, args{"id": "n1"})
	if len(res.Content) != 0 || res.IsError || deletes(r) != 0 {
		t.Errorf("a question carries no content and runs nothing: %+v, deletes %d", res, deletes(r))
	}
	entries := r.audit.all()
	if last := entries[len(entries)-1]; last.Tool != "task_delete" || last.Result != "awaiting_confirmation" {
		t.Errorf("audit = %+v", last)
	}
}

func TestConfirmStaysOptionalInTheSchema(t *testing.T) {
	r := newRig(t, nil)
	s := schemaOf(t, toolNames(t, r.connect(t, token(t, "u1", nil)))["task_delete"])
	if _, has := s["properties"].(map[string]any)["confirm"]; !has {
		t.Error("task_delete still offers confirm")
	}
	if req, _ := s["required"].([]any); len(req) != 1 || req[0] != "id" {
		t.Errorf("required = %v, want only the key", req)
	}
}

func TestTheConfirmKeyIsNotTheCursorKey(t *testing.T) {
	ts := toolSet{keys: mcpserver.FixedGatewayKey(gatewayKey)}
	ck, _ := cursorKey(ts, testCaller)
	sk, ok := confirmKey(ts, testCaller)
	if !ok || string(ck) == string(sk) {
		t.Error("a cursor and a confirmation state must not be signed with the same key")
	}
}

func TestWithoutAGatewayKeyAnElicitingClientGetsTheOldRefusal(t *testing.T) {
	ctx := context.WithValue(t.Context(), callInputKey{}, callInput{canElicit: true})
	ts := toolSet{clock: time.Now}
	_, err := ts.confirm(ctx, testCaller, "task_delete", toolArgs{}, "Delete?")
	if err == nil || !strings.Contains(err.Error(), "confirm: true") {
		t.Errorf("err = %v, want the refusal asking for confirm: true", err)
	}
	var p pendingInput
	if errors.As(err, &p) {
		t.Error("no key, so no state can be signed and no question may be sent")
	}
}

func TestOnlyAFormCapableClientOnTheNewProtocolCanBeAsked(t *testing.T) {
	form := &sdk.ClientCapabilities{Elicitation: &sdk.ElicitationCapabilities{Form: &sdk.FormElicitationCapabilities{}}}
	urlOnly := &sdk.ClientCapabilities{Elicitation: &sdk.ElicitationCapabilities{URL: &sdk.URLElicitationCapabilities{}}}
	empty := &sdk.ClientCapabilities{Elicitation: &sdk.ElicitationCapabilities{}}
	cases := map[string]struct {
		p    *sdk.InitializeParams
		want bool
	}{
		"nil":              {nil, false},
		"no capabilities":  {&sdk.InitializeParams{ProtocolVersion: newProtocol}, false},
		"no elicitation":   {&sdk.InitializeParams{ProtocolVersion: newProtocol, Capabilities: &sdk.ClientCapabilities{}}, false},
		"form, old":        {&sdk.InitializeParams{ProtocolVersion: oldProtocol, Capabilities: form}, false},
		"form, new":        {&sdk.InitializeParams{ProtocolVersion: newProtocol, Capabilities: form}, true},
		"empty means form": {&sdk.InitializeParams{ProtocolVersion: newProtocol, Capabilities: empty}, true},
		"url only":         {&sdk.InitializeParams{ProtocolVersion: newProtocol, Capabilities: urlOnly}, false},
	}
	for name, c := range cases {
		if got := canElicitForm(c.p); got != c.want {
			t.Errorf("%s: canElicitForm = %v, want %v", name, got, c.want)
		}
	}
}

func TestAStateWithAnAlteredSignatureIsRefused(t *testing.T) {
	key := []byte("k")
	want := confirmPayload{V: confirmVersion, Sub: "u", Tool: "t", ArgsHash: "h", Exp: time.Now().Add(time.Minute).Unix()}
	tok := sealConfirm(key, want)
	if !stateMatches(key, tok, want, time.Now()) {
		t.Fatal("a fresh state for the same call must match")
	}
	if stateMatches([]byte("other"), tok, want, time.Now()) {
		t.Error("a state signed with another key must not match")
	}
}

type noKey struct{}

func (noKey) KeyFor(string) string { return "" }

func TestConfirmRefusesWhatItCannotReadOrSign(t *testing.T) {
	if (pendingInput{}).Error() == "" {
		t.Error("a pending input has a message")
	}
	if _, ok := confirmKey(toolSet{keys: noKey{}}, testCaller); ok {
		t.Error("a project with no gateway key has no confirm key")
	}
	if _, err := confirmArgsHash(toolArgs{"id": json.RawMessage(`{`)}); err == nil {
		t.Error("arguments that are not JSON must be refused")
	}
	if _, err := outcomeOf(nil); err == nil {
		t.Error("an answer that is not a form answer (here none at all) must be refused")
	}
	ts := toolSet{keys: mcpserver.FixedGatewayKey(gatewayKey), clock: time.Now}
	if _, err := ts.confirm(t.Context(), testCaller, "t", toolArgs{"confirm": json.RawMessage(`"yes"`)}, "?"); err == nil {
		t.Error("confirm of the wrong type must be refused")
	}
	if _, err := ts.confirm(t.Context(), testCaller, "t", toolArgs{"id": json.RawMessage(`{`)}, "?"); err == nil {
		t.Error("unreadable arguments must be refused")
	}
}

func TestMalformedStatesAreRefused(t *testing.T) {
	key := []byte("k")
	want := confirmPayload{V: confirmVersion, Exp: time.Now().Add(time.Minute).Unix()}
	enc := base64.RawURLEncoding
	signed := func(body string) string {
		return enc.EncodeToString([]byte(body)) + "." + enc.EncodeToString(sign(key, []byte(body)))
	}
	for name, tok := range map[string]string{
		"not base64":    "!!.!!",
		"not JSON":      signed("junk"),
		"other version": signed(`{"v":2}`),
	} {
		if stateMatches(key, tok, want, time.Now()) {
			t.Errorf("%s: matched", name)
		}
	}
}

func TestDeleteWithNoKeyIsRefusedBeforeAsking(t *testing.T) {
	r := newRig(t, nil)
	cs := r.connectAs(t, token(t, "u1", nil), clientOpts{version: newProtocol, handler: (&asked{}).handler(yes)})
	if res, err := deleteCall(cs, args{}); err != nil || !res.IsError || deletes(r) != 0 {
		t.Errorf("res %+v err %v", res, err)
	}
}

// L3: ids above 2^53 that differ only in their low bits are different arguments. Read as float64 they were
// the same number, so a confirmation asked for one could be answered for the other.
func TestConfirmArgsHashSeparatesIntegersAboveTwoToThe53(t *testing.T) {
	hash := func(id string) string {
		h, err := confirmArgsHash(toolArgs{"id": json.RawMessage(id), "nested": json.RawMessage(`{"ids":[` + id + `]}`)})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if hash("9007199254740993") == hash("9007199254740992") {
		t.Error("two ids a unit apart above 2^53 hash alike")
	}
	if hash("9223372036854775807") == hash("9223372036854775806") {
		t.Error("two ids at the top of int64 hash alike")
	}
	spaced, _ := confirmArgsHash(toolArgs{"b": json.RawMessage(` 2 `), "a": json.RawMessage(`{"y":1,  "x":2}`)})
	tight, _ := confirmArgsHash(toolArgs{"a": json.RawMessage(`{"x":2,"y":1}`), "b": json.RawMessage(`2`)})
	if spaced != tight {
		t.Error("key order and spacing must not change the hash")
	}
}
