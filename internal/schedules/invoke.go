package schedules

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/supatype/server/internal/schedules/spec"
)

// ScheduleHeader names the job on the call, so a function serving both the app and a timed job can tell
// them apart without reading the token.
const ScheduleHeader = "X-Supatype-Schedule"

// maxAnswer bounds how much of a function's answer is read before it is dropped.
const maxAnswer = 1 << 20

// Doer is the part of an HTTP client the invoker uses.
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

// FunctionInvoker calls a job's function as an ordinary edge function: a POST to the address the
// /functions/v1 proxy forwards that function to, with the job's internal token as the bearer.
type FunctionInvoker struct {
	// Resolve is the URL of an edge function on the worker that serves it (gateway.functionInvokeURL).
	Resolve func(function string) (string, error)
	// Secret is the project's JWT secret the internal token is signed with. Empty sends no token.
	Secret string
	// WorkerSecret signs the probe, which the worker answers itself (package workerauth). A call of the
	// function is never signed, since that request reaches the project's code.
	WorkerSecret string
	// Client makes the request. Nil means a default client.
	Client Doer
	// Now is the clock the token's lifetime starts from. Nil means time.Now.
	Now func() time.Time
}

// Invoke makes one call and reduces its answer to a Result. The function's own answer is read and
// dropped: only its status and the outcome leave this function.
func (f *FunctionInvoker) Invoke(ctx context.Context, job *spec.Job, due time.Time) Result {
	res, _ := f.post(ctx, BatchCall{
		Job: job.Name, Function: job.Schedule.Function,
		Timeout: time.Duration(job.Schedule.TimeoutMs()) * time.Millisecond,
		Body:    callBody{payload(job.Name, due)},
	}, false)
	return res
}

// InvokeBatch makes one queue handler call, the same way, and returns the answer of a 2xx.
func (f *FunctionInvoker) InvokeBatch(ctx context.Context, call BatchCall) (Result, []byte) {
	return f.post(ctx, call, true)
}

// Ready says why the function cannot be called, or nil.
func (f *FunctionInvoker) Ready(function string) error {
	_, err := f.Resolve(function)
	return err
}

// post sends one call within its timeout, with the job's internal token as the bearer.
func (f *FunctionInvoker) post(ctx context.Context, call BatchCall, wantsAnswer bool) (Result, []byte) {
	ctx, cancel := context.WithTimeout(ctx, call.Timeout)
	defer cancel()
	req, err := f.request(ctx, call)
	if err != nil {
		return Result{Outcome: OutcomeError, Reason: err.Error()}, nil
	}
	// A call that never had a connection did not reach the function.
	var connected atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}))
	resp, err := f.client(wantsAnswer).Do(req)
	if err != nil {
		return Result{
			Outcome: OutcomeUnavailable, Reason: "calling the function: " + err.Error(),
			Unreached: f.Client == nil && !connected.Load(),
		}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	if wantsAnswer {
		return answerOf(resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswer))
	return resultOf(resp.StatusCode), nil
}

// client is what makes the call. A handler's call follows no redirect: the batch goes to the
// function and nowhere it points.
func (f *FunctionInvoker) client(handler bool) Doer {
	switch {
	case f.Client != nil:
		return f.Client
	case handler:
		return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	default:
		return &http.Client{}
	}
}

func (f *FunctionInvoker) request(ctx context.Context, call BatchCall) (*http.Request, error) {
	url, err := f.Resolve(call.Function)
	if err != nil {
		return nil, fmt.Errorf("resolving the function: %w", err)
	}
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	token, err := MintToken(f.Secret, call.Job, now(), call.Timeout)
	if err != nil {
		return nil, fmt.Errorf("minting the internal token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, call.Body.reader())
	if err != nil {
		return nil, fmt.Errorf("building the request: %w", err)
	}
	req.ContentLength = call.Body.length()
	req.GetBody = func() (io.ReadCloser, error) { return call.Body.reader(), nil }
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ScheduleHeader, call.Job)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, nil
}

// answerOf reads what a queue handler's function answered. Only a 2xx has an answer, and one larger
// than maxAnswer is not read in part.
func answerOf(resp *http.Response) (Result, []byte) {
	res := resultOf(resp.StatusCode)
	if res.Outcome == OutcomeOK && (resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices) {
		res = Result{Outcome: OutcomeRejected, Status: resp.StatusCode}
	}
	if res.Outcome != OutcomeOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswer))
		return res, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return Result{Outcome: OutcomeUnavailable, Reason: "reading the function's answer: " + err.Error()}, nil
	}
	if len(body) > maxAnswer {
		return Result{Outcome: OutcomeError, Reason: "the function's answer is too large"}, nil
	}
	return res, body
}

// payload is the body of the call: the job's name and the moment it was scheduled for. The name is
// restricted to lowercase letters, digits, - and _ (spec.Compile), so quoting it is safe JSON.
func payload(name string, due time.Time) []byte {
	return []byte(fmt.Sprintf(`{"schedule":%q,"scheduledFor":%q}`, name, due.UTC().Format(time.RFC3339)))
}

// resultOf is what a function's status means for a timed job. There is nobody to refuse: a function that
// answers 4xx has failed the run as much as one that does not answer.
func resultOf(status int) Result {
	switch {
	case status >= http.StatusInternalServerError:
		return Result{Outcome: OutcomeUnavailable, Reason: "function answered " + strconv.Itoa(status)}
	case status >= http.StatusBadRequest:
		return Result{Outcome: OutcomeRejected, Status: status}
	default:
		return Result{Outcome: OutcomeOK}
	}
}
