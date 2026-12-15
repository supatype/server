package schedules

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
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
	// Client makes the request. Nil means a default client.
	Client Doer
	// Now is the clock the token's lifetime starts from. Nil means time.Now.
	Now func() time.Time
}

// Invoke makes one call and reduces its answer to a Result. The function's own answer is read and
// dropped: only its status and the outcome leave this function.
func (f *FunctionInvoker) Invoke(ctx context.Context, job *spec.Job, due time.Time) Result {
	url, err := f.Resolve(job.Schedule.Function)
	if err != nil {
		return Result{Outcome: OutcomeError, Reason: "resolving the function: " + err.Error()}
	}
	timeout := time.Duration(job.Schedule.TimeoutMs()) * time.Millisecond
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	token, err := MintToken(f.Secret, job.Name, now(), timeout)
	if err != nil {
		return Result{Outcome: OutcomeError, Reason: "minting the internal token: " + err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload(job.Name, due)))
	if err != nil {
		return Result{Outcome: OutcomeError, Reason: "building the request: " + err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ScheduleHeader, job.Name)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return f.send(req)
}

// send makes the request and says what its answer means for the run.
func (f *FunctionInvoker) send(req *http.Request) Result {
	var client Doer = &http.Client{}
	if f.Client != nil {
		client = f.Client
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{Outcome: OutcomeUnavailable, Reason: "calling the function: " + err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswer))
	return resultOf(resp.StatusCode)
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
