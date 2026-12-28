package schedules

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func answering(t *testing.T, status int, body string, got *seen) *FunctionInvoker {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.record(r)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return invokerFor(srv, secret)
}

func batchCall() BatchCall {
	return BatchCall{Job: "queue:email", Function: "send-email", Timeout: 5 * time.Second, Body: callBody{[]byte(`{"queue":"email"}`)}}
}

func TestABatchCallCarriesTheInternalTokenAndReturnsTheAnswer(t *testing.T) {
	var got seen
	res, body := answering(t, http.StatusOK, `{"ack":["0:1"]}`, &got).InvokeBatch(t.Context(), batchCall())
	if res.Outcome != OutcomeOK || string(body) != `{"ack":["0:1"]}` {
		t.Fatalf("result %+v body %q", res, body)
	}
	if got.path != "/functions/v1/send-email" || got.body != `{"queue":"email"}` || got.header.Get(ScheduleHeader) != "queue:email" {
		t.Errorf("request %s %s %v", got.path, got.body, got.header)
	}
	if !strings.HasPrefix(got.header.Get("Authorization"), "Bearer ") {
		t.Errorf("no token: %v", got.header)
	}
}

func TestABatchCallThatIsNot2xxOrIsTooLargeHasNoAnswer(t *testing.T) {
	var got seen
	cases := []struct {
		status  int
		body    string
		outcome string
	}{
		{http.StatusNotModified, "", OutcomeRejected},
		{http.StatusBadRequest, `{"ack":["0:1"]}`, OutcomeRejected},
		{http.StatusBadGateway, `{"ack":["0:1"]}`, OutcomeUnavailable},
		{http.StatusOK, `{"ack":["` + strings.Repeat("x", maxAnswer) + `"]}`, OutcomeError},
	}
	for _, c := range cases {
		res, body := answering(t, c.status, c.body, &got).InvokeBatch(t.Context(), batchCall())
		if res.Outcome != c.outcome || body != nil {
			t.Errorf("status %d: result %+v body of %d bytes", c.status, res, len(body))
		}
	}
}

func TestABatchCallStopsAtItsTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	call := batchCall()
	call.Timeout = 20 * time.Millisecond
	if res, _ := invokerFor(srv, secret).InvokeBatch(t.Context(), call); res.Outcome != OutcomeUnavailable {
		t.Errorf("result = %+v", res)
	}
}

func TestReadyIsWhetherTheFunctionResolves(t *testing.T) {
	f := &FunctionInvoker{Resolve: func(string) (string, error) { return "", errors.New("off") }}
	if f.Ready("x") == nil {
		t.Error("an unresolvable function is ready")
	}
}
