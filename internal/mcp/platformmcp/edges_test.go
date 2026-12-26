package platformmcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/supatype/server/internal/mcp/mcpserver"
)

func TestHandlerRefusesMissingDependencies(t *testing.T) {
	full := Deps{Resource: testResource, Issuer: testIssuer, ControlPlaneURL: "http://cp", ProofKey: testKey, Audit: &recordingAuditor{}}
	cases := map[string]func(*Deps){
		"audit":     func(d *Deps) { d.Audit = nil },
		"resource":  func(d *Deps) { d.Resource = "" },
		"issuer":    func(d *Deps) { d.Issuer = "" },
		"control":   func(d *Deps) { d.ControlPlaneURL = "" },
		"proof key": func(d *Deps) { d.ProofKey = "" },
	}
	for name, strip := range cases {
		d := full
		strip(&d)
		if h, err := Handler(d); err == nil || h != nil {
			t.Errorf("without %s: handler %v, err %v; want a refusal", name, h, err)
		}
	}
	if _, err := Handler(full); err != nil {
		t.Fatalf("complete deps refused: %v", err)
	}
}

// A control plane that answers a redirect is not followed: the answer is the redirect itself, so a
// call can never be sent on to another host with the caller's token.
func TestDefaultClientNeverFollowsARedirect(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	resp, err := defaultClient().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || hits != 1 {
		t.Errorf("status %d after %d hits, want the redirect answered as it is after 1", resp.StatusCode, hits)
	}
}

func testControlPlane(base string, client *http.Client) controlPlane {
	return controlPlane{base: base, key: testKey, http: client, clock: time.Now}
}

func TestControlPlaneGetFailures(t *testing.T) {
	huge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", maxAnswerBytes+1)))
	}))
	defer huge.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	cases := map[string]controlPlane{
		"unbuildable request": testControlPlane("http://host\x7f", http.DefaultClient),
		"unreachable":         testControlPlane(closed.URL, http.DefaultClient),
		"answer too large":    testControlPlane(huge.URL, http.DefaultClient),
	}
	for name, cp := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := cp.get(context.Background(), "tok", "/x"); err == nil {
				t.Fatal("want an error")
			}
			var out []organisation
			_, err := fetch(context.Background(), cp, "tok", "/x", &out)
			if r, ok := err.(refusal); !ok || r.denied || !strings.Contains(r.message, "could not be reached") {
				t.Errorf("fetch err = %v, want the could-not-be-reached refusal", err)
			}
		})
	}
}

func TestFetchRefusesAnAnswerItCannotRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{not json")) }))
	defer srv.Close()
	var out []organisation
	_, err := fetch(context.Background(), testControlPlane(srv.URL, srv.Client()), "tok", "/x", &out)
	if r, ok := err.(refusal); !ok || r.denied || !strings.Contains(r.message, "could not read") {
		t.Errorf("err = %v, want the could-not-read refusal", err)
	}
}

func TestNoDataIsAnEmptyListNotNull(t *testing.T) {
	r := newRig(t, 0)
	r.cp.reply(http.StatusOK, `{"data":null}`)
	cs := r.connect(t, mint(t, claims()))
	for tool, key := range map[string]string{"list_organizations": "organisations", "list_projects": "projects"} {
		if got := string(structured(t, callTool(t, cs, tool, nil))[key]); got != "[]" {
			t.Errorf("%s %s = %s, want []", tool, key, got)
		}
	}
}

func TestIdentityOfRefusesWhatTheBearerCheckDidNotAttach(t *testing.T) {
	for name, info := range map[string]*auth.TokenInfo{
		"no token info":    nil,
		"no extra":         {},
		"wrong extra type": {Extra: map[string]any{identityExtra: "someone"}},
	} {
		if _, ok := identityOf(info); ok {
			t.Errorf("%s: an identity was recovered", name)
		}
	}
	if _, ok := identityFrom(context.Background()); ok {
		t.Error("an identity was recovered from a context with no token")
	}
}

func TestACallWithNoVerifiedIdentityIsAToolErrorAndCallsNothing(t *testing.T) {
	cp := newFakeControlPlane(t)
	e := tools{cp: testControlPlane(cp.srv.URL, cp.srv.Client()), frame: mcpserver.Frame[string]{
		Audit: &recordingAuditor{}, Clock: time.Now, Limit: mcpserver.NewLimiter[string](0), Busy: busyMessage,
	}}
	handler := account(e, "list_organizations", plain(organisationsRoute),
		func(d []organisation) listOrganisationsOutput { return listOrganisationsOutput{Organisations: d} })
	for name, req := range map[string]*sdk.CallToolRequest{
		"no request":    nil,
		"no extra":      {},
		"no token info": {Extra: &sdk.RequestExtra{}},
	} {
		res, _, err := handler(context.Background(), req, listOrganisationsInput{})
		if err != nil || res == nil || !res.IsError || !strings.Contains(textOf(res), "no verified identity") {
			t.Errorf("%s: res %v err %v, want a tool error naming the missing identity", name, res, err)
		}
	}
	if n := len(cp.requests()); n != 0 {
		t.Errorf("%d control plane calls, want none", n)
	}
}

// Only a POST that carries an identity is held back for the token check: anything else passes
// straight through to the endpoint.
func TestHoldUntilCheckedPassesThroughWhatItDoesNotHold(t *testing.T) {
	var served int
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served++
		w.WriteHeader(http.StatusTeapot)
	})
	h := holdUntilChecked(next, "challenge")
	verify := func(context.Context, string, *http.Request) (*auth.TokenInfo, error) {
		return &auth.TokenInfo{Extra: map[string]any{identityExtra: identity{state: &callState{}}}, Expiration: time.Now().Add(time.Hour)}, nil
	}
	withID := func(method string) *http.Request {
		r := httptest.NewRequest(method, "/mcp", nil)
		r.Header.Set("Authorization", "Bearer t")
		return r
	}
	checked := auth.RequireBearerToken(verify, nil)(h)
	for name, req := range map[string]*http.Request{
		"post without identity": httptest.NewRequest(http.MethodPost, "/mcp", nil),
		"get with identity":     withID(http.MethodGet),
	} {
		rec := httptest.NewRecorder()
		serve := h
		if req.Header.Get("Authorization") != "" {
			serve = checked
		}
		serve.ServeHTTP(rec, req)
		if rec.Code != http.StatusTeapot {
			t.Errorf("%s: status %d, want the endpoint's own 418", name, rec.Code)
		}
	}
	if served != 2 {
		t.Errorf("endpoint served %d requests, want 2", served)
	}
}

func TestHeldResponseKeepsTheFirstStatusAndReleasesItWhole(t *testing.T) {
	h := &heldResponse{header: http.Header{}}
	h.Header().Set("X-A", "1")
	h.WriteHeader(http.StatusAccepted)
	h.WriteHeader(http.StatusTeapot)
	h.Flush()
	if _, err := h.Write([]byte("body")); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.release(rec)
	if rec.Code != http.StatusAccepted || rec.Body.String() != "body" || rec.Header().Get("X-A") != "1" {
		t.Errorf("released %d %q %v, want 202 with the body and header", rec.Code, rec.Body.String(), rec.Header())
	}

	empty := httptest.NewRecorder()
	(&heldResponse{header: http.Header{}}).release(empty)
	if empty.Code != http.StatusOK {
		t.Errorf("a response that wrote nothing released as %d, want 200", empty.Code)
	}

	implicit := &heldResponse{header: http.Header{}}
	_, _ = implicit.Write([]byte("x"))
	if implicit.status != http.StatusOK {
		t.Errorf("a write with no header set status %d, want 200", implicit.status)
	}
}

func TestHeldResponseStreamsAnEventStreamBeforeRelease(t *testing.T) {
	rec := httptest.NewRecorder()
	h := &heldResponse{real: rec, header: http.Header{}}
	h.Header().Set("Content-Type", "text/event-stream")
	h.WriteHeader(http.StatusOK)
	if !h.committed || !rec.Flushed || rec.Code != http.StatusOK {
		t.Fatalf("stream was not committed and flushed: committed=%v flushed=%v code=%d", h.committed, rec.Flushed, rec.Code)
	}
	if _, err := h.Write([]byte("data: one\n\n")); err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != "data: one\n\n" || h.body.Len() != 0 {
		t.Errorf("got body %q with %d buffered bytes, want it streamed with nothing buffered", rec.Body.String(), h.body.Len())
	}
}

func TestHeldResponseKeepsARefusedEventStreamBufferedForThe401(t *testing.T) {
	rec := httptest.NewRecorder()
	refused := true
	h := &heldResponse{real: rec, header: http.Header{}, refused: func() bool { return refused }}
	h.Header().Set("Content-Type", "text/event-stream")
	_, _ = h.Write([]byte("data: error\n\n"))
	if h.committed || rec.Body.Len() != 0 {
		t.Fatalf("a refused response was streamed early: committed=%v body=%q", h.committed, rec.Body.String())
	}
	if h.body.String() != "data: error\n\n" {
		t.Errorf("buffered body %q, want the event", h.body.String())
	}
}
