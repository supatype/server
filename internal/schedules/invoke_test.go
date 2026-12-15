package schedules

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"

	"github.com/supatype/server/internal/schedules/spec"
)

// #nosec G101 -- a value made up for these tests, not a credential
const secret = "a-project-jwt-secret-for-tests"

// seen is what the function received.
type seen struct {
	mu      sync.Mutex
	method  string
	path    string
	header  http.Header
	body    string
	started int
}

func (s *seen) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.method, s.path, s.header, s.body = r.Method, r.URL.Path, r.Header.Clone(), string(body)
	s.started++
}

// function serves the edge functions route with a handler that answers status, and records the request.
func function(t *testing.T, status int, got *seen) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.record(r)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"secret":"never logged"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func invokerFor(srv *httptest.Server, signed string) *FunctionInvoker {
	return &FunctionInvoker{
		Resolve: func(fn string) (string, error) { return srv.URL + "/functions/v1/" + fn, nil },
		Secret:  signed,
		Now:     func() time.Time { return time.Date(2026, 12, 12, 10, 1, 0, 0, time.UTC) },
	}
}

func jobOf(t *testing.T, s spec.Schedule) *spec.Job {
	t.Helper()
	job, err := spec.Compile("poll", s)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestACallGoesToTheEdgeFunctionWithTheInternalTokenAsItsBearerAndTheJobsName(t *testing.T) {
	var got seen
	srv := function(t, http.StatusNoContent, &got)
	job := jobOf(t, spec.Schedule{Function: "poll-stock", Timeout: 4000, Every: 900})
	due := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	res := invokerFor(srv, secret).Invoke(t.Context(), job, due)

	if res.Outcome != OutcomeOK || res.Status != 0 || res.Reason != "" {
		t.Fatalf("result = %+v", res)
	}
	if got.method != http.MethodPost || got.path != "/functions/v1/poll-stock" {
		t.Errorf("request = %s %s", got.method, got.path)
	}
	if got.header.Get(ScheduleHeader) != "poll" || got.header.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", got.header)
	}
	if got.header.Get("X-Supatype-Hook") != "" || got.header.Get("webhook-signature") != "" {
		t.Errorf("a timed job's call carries hook headers: %v", got.header)
	}
	if want := `{"schedule":"poll","scheduledFor":"2026-12-12T10:00:00Z"}`; got.body != want {
		t.Errorf("body = %s, want %s", got.body, want)
	}

	bearer, ok := strings.CutPrefix(got.header.Get("Authorization"), "Bearer ")
	if !ok {
		t.Fatalf("Authorization = %q", got.header.Get("Authorization"))
	}
	claims := jwt.MapClaims{}
	if _, err := jwt.ParseWithClaims(bearer, claims, func(*jwt.Token) (any, error) { return []byte(secret), nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithTimeFunc(func() time.Time { return time.Date(2026, 12, 12, 10, 1, 5, 0, time.UTC) })); err != nil {
		t.Fatalf("the internal token does not verify with the JWT secret: %v", err)
	}
	if claims["iss"] != Issuer || claims["sub"] != "schedule:poll" || claims[JobClaim] != "poll" {
		t.Errorf("claims = %v", claims)
	}
	if _, hasRole := claims["role"]; hasRole {
		t.Error("the internal token carries a role: it must grant nothing to the data API")
	}
}

func TestACallWithNoSecretHasNoToken(t *testing.T) {
	var got seen
	srv := function(t, http.StatusOK, &got)
	inv := invokerFor(srv, "")
	inv.Now = nil // the default clock; with no secret it is never read for a token
	res := inv.Invoke(t.Context(), jobOf(t, spec.Schedule{Function: "f", Every: 60}), time.Now())
	if res.Outcome != OutcomeOK {
		t.Fatalf("result = %+v", res)
	}
	if got.header.Get("Authorization") != "" {
		t.Errorf("a call with no secret carried %v", got.header)
	}
}

func TestAFunctionThatAnswers4xxHasRejectedTheRunAnd5xxIsUnavailable(t *testing.T) {
	var got seen
	for _, c := range []struct {
		status int
		want   Result
	}{
		{http.StatusUnprocessableEntity, Result{Outcome: OutcomeRejected, Status: 422}},
		{http.StatusInternalServerError, Result{Outcome: OutcomeUnavailable, Reason: "function answered 500"}},
		{http.StatusFound, Result{Outcome: OutcomeOK}},
	} {
		srv := function(t, c.status, &got)
		res := invokerFor(srv, secret).Invoke(t.Context(), jobOf(t, spec.Schedule{Function: "f", Every: 60}), time.Now())
		if res != c.want {
			t.Errorf("status %d: result = %+v, want %+v", c.status, res, c.want)
		}
	}
}

func TestAFunctionThatIsDownIsUnavailable(t *testing.T) {
	var got seen
	srv := function(t, http.StatusOK, &got)
	srv.Close()
	res := invokerFor(srv, secret).Invoke(t.Context(), jobOf(t, spec.Schedule{Function: "f", Every: 60}), time.Now())
	if res.Outcome != OutcomeUnavailable || !strings.Contains(res.Reason, "calling the function") {
		t.Errorf("result = %+v", res)
	}
}

func TestACallIsCutOffAtTheJobsTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	start := time.Now()
	res := invokerFor(srv, secret).Invoke(t.Context(), jobOf(t, spec.Schedule{Function: "f", Timeout: 50, Every: 60}), time.Now())
	if res.Outcome != OutcomeUnavailable {
		t.Errorf("result = %+v", res)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("a job with a 50 ms timeout took %v", elapsed)
	}
}

func TestAFunctionThatCannotBeResolvedIsAnErrorAndMakesNoRequest(t *testing.T) {
	var got seen
	srv := function(t, http.StatusOK, &got)
	inv := invokerFor(srv, secret)
	inv.Resolve = func(string) (string, error) { return "", errors.New("function not registered for this tenant") }
	res := inv.Invoke(t.Context(), jobOf(t, spec.Schedule{Function: "f", Every: 60}), time.Now())
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "function not registered") {
		t.Errorf("result = %+v", res)
	}
	if got.started != 0 {
		t.Error("a request was made to a function that could not be resolved")
	}
}

func TestAFunctionAddressThatIsNotAURLIsAnErrorAndMakesNoRequest(t *testing.T) {
	inv := &FunctionInvoker{Resolve: func(string) (string, error) { return "http://[::1", nil }}
	res := inv.Invoke(t.Context(), jobOf(t, spec.Schedule{Function: "f", Every: 60}), time.Now())
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "building the request") {
		t.Errorf("result = %+v", res)
	}
}

type doerFunc func(*http.Request) (*http.Response, error)

func (f doerFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestTheClientIsTheOneGiven(t *testing.T) {
	var used bool
	inv := &FunctionInvoker{
		Resolve: func(string) (string, error) { return "http://worker.invalid/functions/v1/f", nil },
		Client: doerFunc(func(*http.Request) (*http.Response, error) {
			used = true
			return nil, errors.New("no route")
		}),
	}
	res := inv.Invoke(t.Context(), jobOf(t, spec.Schedule{Function: "f", Every: 60}), time.Now())
	if !used || res.Outcome != OutcomeUnavailable {
		t.Errorf("used %v, result %+v", used, res)
	}
}
