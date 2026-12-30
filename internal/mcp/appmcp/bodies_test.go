package appmcp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/bodybudget"
	"github.com/supatype/server/internal/proxy"
)

// post sends a raw request to the MCP. A negative length is one the client did not state.
func (r *rig) post(t *testing.T, tok string, body io.Reader, length int64) (int, http.Header, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, Path, body)
	req.ContentLength = length
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Header(), rec.Body.String()
}

// neverRead fails the test when a refused request's body is read.
type neverRead struct{ t *testing.T }

func (n neverRead) Read([]byte) (int, error) {
	n.t.Error("the body of a refused request was read")
	return 0, io.EOF
}

const rawListCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task_list","arguments":{}}}`

// bigCall is a tools/call of about n bytes, with the id written last as the TypeScript and Python SDKs do.
func bigCall(n int, id string) string {
	return `{"method":"tools/call","params":{"name":"task_create","arguments":{"title":"` + strings.Repeat("a", n) + `"}},"jsonrpc":"2.0","id":` + id + `}`
}

// smallBodies has room for three large requests, one a user.
func smallBodies() *bodybudget.Budget {
	return bodybudget.New(bodybudget.Limits{
		Shares: bodybudget.Shares{Size: 4 * maxRequestBody, PerProject: 4 * maxRequestBody, PerUser: maxRequestBody},
		Values: bodybudget.Shares{PerUser: 1 << 20}, Largest: maxRequestBody, MaxWaiting: 8, Grace: time.Minute,
	})
}

func takeAll(t *testing.T, b *bodybudget.Budget, users ...string) (free func()) {
	t.Helper()
	var held []*bodybudget.Share
	for _, user := range users {
		s, ref := b.Take(t.Context(), bodybudget.Ask{Project: string(testTenant), User: user, Length: maxRequestBody})
		if ref != nil {
			t.Fatalf("no room for %s: %+v", user, ref)
		}
		held = append(held, s)
	}
	return func() {
		for _, s := range held {
			s.Release()
		}
	}
}

// toolErrorOf is the id and the text of a JSON-RPC answer that is a tool error.
func toolErrorOf(t *testing.T, body string) (id, text string) {
	t.Helper()
	var a struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  struct {
			IsError bool `json:"isError"`
			Content []struct{ Type, Text string }
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &a); err != nil || a.Version != "2.0" || !a.Result.IsError || len(a.Result.Content) != 1 {
		t.Fatalf("not a tool error: %.300s", body)
	}
	return string(a.ID), a.Result.Content[0].Text
}

func TestACallThereIsNoRoomForIsToldThatItDidNotRun(t *testing.T) {
	bodies := smallBodies()
	r := newRig(t, func(d *Deps) { d.Bodies = bodies })
	u1 := token(t, "u1", nil)
	big := bigCall(200<<10, `"call-7"`)
	free := takeAll(t, bodies, "u1")
	code, h, body := r.post(t, u1, strings.NewReader(big), int64(len(big)))
	if id, text := toolErrorOf(t, body); code != http.StatusOK || h.Get("Content-Type") != "application/json" || id != `"call-7"` ||
		!strings.Contains(text, "did not run: this user's calls already hold") {
		t.Errorf("over the user's share: %d %v %s %s", code, h, id, text)
	}
	free()
	defer takeAll(t, bodies, "u2", "u3", "u4")()
	_, _, body = r.post(t, u1, strings.NewReader(big), int64(len(big)))
	if _, text := toolErrorOf(t, body); !strings.Contains(text, "did not run: this service already holds") {
		t.Errorf("over what the service holds: %s", text)
	}
	if code, _, body := r.post(t, u1, strings.NewReader(rawListCall), int64(len(rawListCall))); code != http.StatusOK || strings.Contains(body, "did not run") {
		t.Errorf("a small call beside large ones: %d %s", code, body)
	}
	if n := r.gw.dataCalls(); n != 1 {
		t.Errorf("%d calls reached the gateway, want the small one", n)
	}
}

// What is no tool call has no tool error: it gets the transport's.
func TestARequestThatIsNoCallIsRefusedByTheTransport(t *testing.T) {
	bodies := smallBodies()
	r := newRig(t, func(d *Deps) { d.Bodies = bodies })
	defer takeAll(t, bodies, "u1")()
	note := strings.Replace(bigCall(200<<10, "1"), "tools/call", "notify/it", 1)
	for name, body := range map[string]string{"another method": note, "no id": strings.Replace(bigCall(200<<10, "1"), `,"id":1`, "", 1), "cut short": bigCall(200<<10, "1")[:100<<10]} {
		code, h, answer := r.post(t, token(t, "u1", nil), strings.NewReader(body), int64(len(bigCall(200<<10, "1"))))
		if code != http.StatusTooManyRequests || h.Get("Retry-After") == "" || !strings.Contains(answer, "too_many_calls") {
			t.Errorf("%s: %d %s", name, code, answer)
		}
	}
}

func TestARequestWaitsForRoomAndTheGatewayIsToldWhatIsLeft(t *testing.T) {
	bodies := smallBodies()
	r := newRig(t, func(d *Deps) { d.Bodies, d.LineWait = bodies, 5*time.Second })
	// Half a second to either side of what is left of whole seconds, for a machine that is busy.
	time.AfterFunc(1500*time.Millisecond, takeAll(t, bodies, "u1"))
	big := bigCall(200<<10, "1")
	start := time.Now()
	_, _, body := r.post(t, token(t, "u1", nil), strings.NewReader(big), int64(len(big)))
	if took := time.Since(start); strings.Contains(body, "did not run") || took < time.Second {
		t.Errorf("after %v: %s", took, body)
	}
	if got := r.gw.seen("/rest/v1/task")[0].Header.Get(proxy.AppMCPLineWaitHeader); got != "3" {
		t.Errorf("the gateway may keep it waiting for %q seconds, want 3", got)
	}
	takeAll(t, bodies, "u1", "u2", "u3")
}

// The second kind of room is for what a body takes once it is taken apart.
func TestADenseCallWaitsForRoomForItsValues(t *testing.T) {
	bodies := smallBodies()
	r := newRig(t, func(d *Deps) { d.Bodies = bodies })
	dense := `{"method":"tools/call","params":{"name":"task_create","arguments":{"x":[` + strings.Repeat("{},", 30<<10) + `{}]}},"id":9}`
	other, ref := bodies.Take(t.Context(), bodybudget.Ask{Project: "other", User: "a", Length: 1})
	if ref != nil || other.Weigh(t.Context(), []byte(dense)) != nil {
		t.Fatal("no room to begin with")
	}
	_, _, body := r.post(t, token(t, "u1", nil), strings.NewReader(dense), int64(len(dense)))
	if id, text := toolErrorOf(t, body); id != "9" || !strings.Contains(text, "this service already holds") {
		t.Errorf("%s: %s", id, text)
	}
}

func TestUsersWhoCallOnPastTheCeilingAreNotReadFor(t *testing.T) {
	bodies := smallBodies()
	r := newRig(t, func(d *Deps) { d.Bodies, d.Limits.PerUserPerMinute = bodies, 1 })
	defer takeAll(t, bodies, "u1")()
	big := bigCall(200<<10, "1")
	var last int
	for range attemptsPerCall + 1 {
		last, _, _ = r.post(t, token(t, "u1", nil), strings.NewReader(big), int64(len(big)))
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("status %d", last)
	}
}

func TestWhatARequestIsToldWhenTheLineIsFull(t *testing.T) {
	if text := noRoomText(&bodybudget.Refusal{Reason: bodybudget.LineFull, Limit: 64}); !strings.Contains(text, "64 calls with as much data") {
		t.Error(text)
	}
}

func TestARequestOverTheMostIsRefused(t *testing.T) {
	r := newRig(t, nil)
	tok := token(t, "u1", nil)
	big := bigCall(maxRequestBody, "3")
	_, _, body := r.post(t, tok, strings.NewReader(big), int64(len(big)))
	if id, text := toolErrorOf(t, body); id != "3" || !strings.Contains(text, "over the 1048576 byte limit") {
		t.Errorf("a call: %s %s", id, text)
	}
	if code, _, body := r.post(t, tok, strings.NewReader("x"), maxScanned+1); code != http.StatusRequestEntityTooLarge || !strings.Contains(body, "too_large") {
		t.Errorf("one far over: %d %s", code, body)
	}
	if code, _, _ := r.post(t, tok, strings.NewReader("{}"), 100); code != http.StatusBadRequest {
		t.Errorf("cut short: %d", code)
	}
	if code, _, _ := r.post(t, tok, strings.NewReader(big), -1); code != http.StatusRequestEntityTooLarge {
		t.Errorf("not stated: %d", code)
	}
}

func TestTheScanFindsTheIDWhereverItIs(t *testing.T) {
	const deep = `"params":{"id":"wrong","method":"wrong","a":[{"id":2}],"s":"\\\" } , {"}`
	long := strings.Repeat("x", 2*maxMember)
	for body, want := range map[string]string{
		`{"id":1,"method":"tools/call",` + deep + `}`:              "1",
		`{` + deep + `, "method" : "tools/call" , "id" : "a,}b" }`: `"a,}b"`,
		`{"method":"tools/call","x":"` + long + `","id":-4}`:       "-4",
		`{"method":"tools/call","id":"` + long + `"}`:              "",
		`{"method":"tools/call","id":null}`:                        "",
		`{"method":"tools/call","id":{"a":1}}`:                     "",
		`{"method":"tools/list","id":1}`:                           "",
		`[{"method":"tools/call","id":1}]`:                         "",
		`{"method":"tools/call"}`:                                  "",
		`}{ nonsense`:                                              "",
	} {
		var whole, byBytes callScan
		_, _ = whole.Write([]byte(body))
		for i := range body {
			_, _ = byBytes.Write([]byte{body[i]})
		}
		for _, s := range []callScan{whole, byBytes} {
			id, ok := s.toolCallID()
			if ok != (want != "") || (ok && string(id) != want) {
				t.Errorf("%.80s: id %s, %v, want %q", body, id, ok, want)
			}
		}
	}
}

// A token is verified by the project's gateway before its request may take any room.
func TestAStrangerTakesNoRoom(t *testing.T) {
	bodies := bodybudget.New(bodybudget.Limits{Largest: maxRequestBody})
	r := newRig(t, func(d *Deps) { d.Bodies = bodies })
	r.gw.verifyStatus = http.StatusUnauthorized
	if code, _, _ := r.post(t, token(t, "u1", nil), neverRead{t}, 100); code != http.StatusUnauthorized {
		t.Errorf("status = %d", code)
	}
}

func TestTheBudgetFollowsTheContainer(t *testing.T) {
	for name, c := range map[string]struct {
		limit   int64
		limited bool
		size    int64
	}{
		"the Cloud's 256 MiB": {256 << 20, true, 16 << 20},
		"too small for any":   {32 << 20, true, 4 * maxRequestBody},
		"no limit":            {0, false, maxBodyBudget},
	} {
		l := DefaultBodies(c.limit, c.limited).Limits()
		if l.Size != c.size || 2*l.PerProject > l.Size-l.Size/8 || 3*l.Values.PerProject > l.Values.Size || l.PerUser > l.PerProject {
			t.Errorf("%s: %+v, want %d in all", name, l, c.size)
		}
	}
}
