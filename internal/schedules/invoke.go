package schedules

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/schedules/spec"
)

// Event is the `X-Supatype-Hook` value of a timed job's call, so a function serving several hooks
// can tell a schedule from a write.
const Event = "schedule"

// FunctionInvoker calls a job's function through the path model hooks and the change-log listener use
// (modelhooks.Dispatcher): a POST to the hooks namespace of the project's functions worker, signed
// with the JWT secret, and here also carrying the job's internal token as its bearer.
type FunctionInvoker struct {
	// Resolve is the URL of a hook function (gateway.hookUpstreamURL).
	Resolve func(function string) (string, error)
	// Secret is the project's JWT secret. Empty leaves the call unsigned and without a token.
	Secret string
	// Client makes the request. Nil means a default client.
	Client modelhooks.Doer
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
	timeoutMs := job.Schedule.TimeoutMs()
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	token, err := MintToken(f.Secret, job.Name, now(), time.Duration(timeoutMs)*time.Millisecond)
	if err != nil {
		return Result{Outcome: OutcomeError, Reason: "minting the internal token: " + err.Error()}
	}
	var client modelhooks.Doer = &http.Client{}
	if f.Client != nil {
		client = f.Client
	}
	dispatcher := modelhooks.NewDispatcher(bearer{inner: client, token: token}, f.Secret)
	out := dispatcher.Call(ctx, url, Event, modelhooks.HookConfigView{TimeoutMs: timeoutMs}, payload(job.Name, due), 0)
	return resultOf(out)
}

// payload is the body of the call: the job's name and the moment it was scheduled for. The name is
// restricted to lowercase letters, digits, - and _ (spec.Compile), so quoting it is safe JSON.
func payload(name string, due time.Time) []byte {
	return []byte(fmt.Sprintf(`{"schedule":%q,"scheduledFor":%q}`, name, due.UTC().Format(time.RFC3339)))
}

// resultOf is what a dispatcher outcome means for a timed job. There is nobody to refuse: a function
// that answers 4xx has failed the run as much as one that does not answer.
func resultOf(out modelhooks.Outcome) Result {
	switch out.Kind {
	case modelhooks.OutcomeReject:
		return Result{Outcome: OutcomeRejected, Status: out.Status}
	case modelhooks.OutcomeUnavailable:
		return Result{Outcome: OutcomeUnavailable, Reason: out.Reason}
	default:
		return Result{Outcome: OutcomeOK}
	}
}

// bearer adds the internal token to every request it sends.
type bearer struct {
	inner modelhooks.Doer
	token string
}

func (b bearer) Do(req *http.Request) (*http.Response, error) {
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.inner.Do(req)
}
