package changelog

import (
	"context"
	"fmt"
	"time"

	"github.com/supatype/server/internal/modelhooks"
)

// Replay outcomes, per dead letter.
const (
	// ReplayDone: the hook answered, so the dead letter is gone.
	ReplayDone = "replayed"
	// ReplayFailed: the hook still did not answer. The dead letter stays, with one more attempt.
	ReplayFailed = "failed"
	// ReplaySkipped: the dead letter cannot be replayed, and stays.
	ReplaySkipped = "skipped"
)

// ReplayResult is what became of one dead letter.
type ReplayResult struct {
	ID         int64  `json:"id"`
	DeliveryID string `json:"deliveryId"`
	Status     string `json:"status"`
	Error      string `json:"error,omitempty"`
}

// ReplayReport is what a replay did.
type ReplayReport struct {
	Results []ReplayResult `json:"results"`
	// More is true when dead letters matched that this replay did not get to. Run it again.
	More bool `json:"more"`
}

// replayBudget is how long one replay goes on starting calls. A gateway in front commonly gives up on
// a request after a minute, and the caller would then never see the report.
const replayBudget = 45 * time.Second

// DeadLetters lists, replays and discards dead letters.
type DeadLetters struct {
	store   DeadLetterStore
	call    caller
	resolve func(function string) (string, error)
	// hooks returns the manifest's hooks as they are configured now. A hook replayed because it was
	// too slow should get the longer limit that was set since. May be nil.
	hooks func() map[string]modelhooks.TableHooksView
	// budget is replayBudget. A test shortens it.
	budget time.Duration
}

// NewDeadLetters builds the service. hooks may be nil.
func NewDeadLetters(store DeadLetterStore, call caller, resolve func(string) (string, error), hooks func() map[string]modelhooks.TableHooksView) *DeadLetters {
	return &DeadLetters{store: store, call: call, resolve: resolve, hooks: hooks, budget: replayBudget}
}

// List returns one page of dead letters, oldest first, without payloads. The filter's limit is read
// as given: bound it first with ListFilter.Bounded.
func (d *DeadLetters) List(ctx context.Context, f ListFilter) ([]DeadLetter, error) {
	return d.store.List(ctx, f)
}

// Discard removes the selected dead letters and returns how many there were. The selector is
// validated here, whatever store sits underneath, and again by the store before it deletes.
func (d *DeadLetters) Discard(ctx context.Context, sel Selector) (int64, error) {
	if err := sel.Validate(); err != nil {
		return 0, err
	}
	return d.store.Delete(ctx, sel)
}

// Replay calls the hook again for each selected dead letter, one attempt each, with the delivery id
// it first had. A dead letter whose hook answers is removed; one whose hook does not stays and has
// the attempt counted. At most MaxReplayBatch run, and none starts once the budget is spent. An error
// means the context ended or the store
// failed, and the report holds what was done before it.
func (d *DeadLetters) Replay(ctx context.Context, sel Selector) (ReplayReport, error) {
	report := ReplayReport{Results: []ReplayResult{}}
	if err := sel.Validate(); err != nil {
		return report, err
	}
	letters, err := d.store.Select(ctx, sel, MaxReplayBatch+1)
	if err != nil {
		return report, err
	}
	if len(letters) > MaxReplayBatch {
		letters, report.More = letters[:MaxReplayBatch], true
	}
	var hooks map[string]modelhooks.TableHooksView
	if d.hooks != nil {
		hooks = d.hooks()
	}
	started := time.Now()
	for _, l := range letters {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if time.Since(started) >= d.budget {
			report.More = true
			break
		}
		report.Results = append(report.Results, d.replayOne(ctx, l, hooks))
	}
	return report, nil
}

// replayOne makes one attempt and settles the dead letter by the answer. The payload is read just
// before the call, so a replay holds one payload at a time.
func (d *DeadLetters) replayOne(ctx context.Context, l DeadLetter, hooks map[string]modelhooks.TableHooksView) ReplayResult {
	res := ReplayResult{ID: l.ID, DeliveryID: l.DeliveryID}
	if l.PayloadDropped {
		res.Status, res.Error = ReplaySkipped, "the payload was too large to keep; discard this one"
		return res
	}
	payload, err := d.store.Payload(ctx, l.ID)
	if err != nil {
		res.Status, res.Error = ReplaySkipped, fmt.Sprintf("the payload could not be read: %v", err)
		return res
	}
	reason, done := attemptOnce(ctx, d.call, d.resolve, delivery(l, payload, hooks), Log())
	if !done {
		res.Status, res.Error = ReplayFailed, reason
		if err := d.store.RecordFailure(ctx, l.ID, reason); err != nil {
			res.Error = fmt.Sprintf("%s (and the attempt could not be counted: %v)", reason, err)
		}
		return res
	}
	res.Status = ReplayDone
	if _, err := d.store.Delete(ctx, Selector{IDs: []int64{l.ID}}); err != nil {
		res.Error = fmt.Sprintf("the hook answered but the dead letter could not be removed: %v", err)
	}
	return res
}

// delivery rebuilds the call the dead letter stands for, with the hook's current timeout if it has
// one and the stored one otherwise.
func delivery(l DeadLetter, payload []byte, hooks map[string]modelhooks.TableHooksView) Delivery {
	view := modelhooks.HookConfigView{TimeoutMs: l.TimeoutMs, OnUnavailable: l.OnUnavailable}
	if ms := hooks[l.Table][l.Event].TimeoutMs; ms > 0 {
		view.TimeoutMs = ms
	}
	return Delivery{
		Event: l.Event, Function: l.Function, View: view, Depth: l.Depth,
		DeliveryID: l.DeliveryID, Body: payload,
		Schema: l.Schema, Table: l.Table, Operation: l.Operation,
	}
}
