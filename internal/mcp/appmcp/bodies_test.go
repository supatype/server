package appmcp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/supatype/server/internal/bodybudget"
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

func TestARequestThereIsNoRoomForIsRefused(t *testing.T) {
	bodies := bodybudget.New(bodybudget.Limits{Size: 4 * maxRequestBody, PerProject: 3 * maxRequestBody, PerUser: maxRequestBody, Largest: maxRequestBody})
	r := newRig(t, func(d *Deps) { d.Bodies = bodies })
	u1 := token(t, "u1", nil)
	held, _ := bodies.Take(string(testTenant), "u1", maxRequestBody)
	code, h, body := r.post(t, u1, strings.NewReader(rawListCall), int64(len(rawListCall)))
	if code != http.StatusTooManyRequests || h.Get("Retry-After") == "" || !strings.Contains(body, "too_many_calls") || !strings.Contains(body, "this user's calls already hold") {
		t.Errorf("over the user's share: %d %v %s", code, h, body)
	}
	held.Release()
	second, _ := bodies.Take(string(testTenant), "u2", maxRequestBody)
	third, _ := bodies.Take(string(testTenant), "u3", maxRequestBody)
	if code, _, body := r.post(t, u1, strings.NewReader(rawListCall), -1); code != http.StatusTooManyRequests || !strings.Contains(body, "this service already holds") {
		t.Errorf("over the project's share, of no stated length: %d %s", code, body)
	}
	if code, _, body := r.post(t, u1, strings.NewReader(rawListCall), int64(len(rawListCall))); code != http.StatusOK {
		t.Errorf("a small call beside large ones: %d %s", code, body)
	}
	dense := "[" + strings.Repeat("{},", 30<<10) + "{}]"
	if code, _, body := r.post(t, u1, strings.NewReader(dense), int64(len(dense))); code != http.StatusTooManyRequests || !strings.Contains(body, "this service already holds") {
		t.Errorf("small on the wire and large in memory: %d %s", code, body)
	}
	if code, _, _ := r.post(t, u1, strings.NewReader("{}"), 100); code != http.StatusBadRequest {
		t.Errorf("cut short: %d", code)
	}
	second.Release()
	third.Release()
	if code, _, body := r.post(t, u1, strings.NewReader(rawListCall), -1); code != http.StatusOK {
		t.Errorf("with room again: %d %s", code, body)
	}
	if last, ref := bodies.Take(string(testTenant), "u1", maxRequestBody); ref != nil {
		t.Errorf("room was not given back: %+v", ref)
	} else {
		last.Release()
	}
}

func TestARequestOverTheMostIsRefused(t *testing.T) {
	r := newRig(t, nil)
	tok := token(t, "u1", nil)
	if code, _, body := r.post(t, tok, neverRead{t}, maxRequestBody+1); code != http.StatusRequestEntityTooLarge || !strings.Contains(body, "too_large") {
		t.Errorf("stated: %d %s", code, body)
	}
	long := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", maxRequestBody) + `"}}`
	if code, _, _ := r.post(t, tok, strings.NewReader(long), -1); code < 400 {
		t.Errorf("not stated: %d", code)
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
		if l.Size != c.size || l.PerProject > l.Size/2 || l.PerUser > l.PerProject {
			t.Errorf("%s: %+v, want %d in all", name, l, c.size)
		}
	}
}
