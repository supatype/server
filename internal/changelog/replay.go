package changelog

import (
	"context"
	"errors"
	"fmt"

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
	// More is true when further dead letters matched than one replay runs. Run it again.
	More bool `json:"more"`
}

// DeadLetters lists, replays and discards dead letters.
type DeadLetters struct {
	store DeadLetterStore
	// run makes the calls, with the sender's timeout and failure wording.
	run *sender
	// timeout returns a hook's timeout as it is configured now, in milliseconds, or 0 for none. A
	// hook replayed because it was too slow should get the longer limit that was set since.
	timeout func(table, event string) int
}

// NewDeadLetters builds the service. timeout may be nil.
func NewDeadLetters(store DeadLetterStore, call caller, resolve func(string) (string, error), timeout func(table, event string) int) *DeadLetters {
	return &DeadLetters{store: store, run: &sender{call: call, resolve: resolve}, timeout: timeout}
}

// List returns one page of dead letters, oldest first, without payloads.
func (d *DeadLetters) List(ctx context.Context, f ListFilter) ([]DeadLetter, error) {
	return d.store.List(ctx, f.bounded())
}

// Discard removes the selected dead letters and returns how many there were.
func (d *DeadLetters) Discard(ctx context.Context, sel Selector) (int64, error) {
	if err := sel.Validate(); err != nil {
		return 0, err
	}
	return d.store.Delete(ctx, sel)
}

// Replay calls the hook again for each selected dead letter, one attempt each, with the delivery id
// it first had. A dead letter whose hook answers is removed; one whose hook does not stays and has
// the attempt counted. At most MaxReplayBatch run. An error means the context ended or the store
// failed, and the report holds what was done before it.
func (d *DeadLetters) Replay(ctx context.Context, sel Selector) (ReplayReport, error) {
	var report ReplayReport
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
	for _, l := range letters {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		report.Results = append(report.Results, d.replayOne(ctx, l))
	}
	return report, nil
}

// replayOne makes one attempt and settles the dead letter by the answer.
func (d *DeadLetters) replayOne(ctx context.Context, l DeadLetter) ReplayResult {
	res := ReplayResult{ID: l.ID, DeliveryID: l.DeliveryID}
	if l.Payload == nil {
		res.Status, res.Error = ReplaySkipped, "the payload was too large to keep; discard this one"
		return res
	}
	reason, done := d.run.try(ctx, d.delivery(l), Log())
	if !done {
		res.Status, res.Error = ReplayFailed, reason
		if err := d.store.RecordFailure(ctx, l.ID, reason); err != nil {
			res.Error = errors.Join(errors.New(reason), err).Error()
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
func (d *DeadLetters) delivery(l DeadLetter) Delivery {
	view := modelhooks.HookConfigView{TimeoutMs: l.TimeoutMs, OnUnavailable: l.OnUnavailable}
	if d.timeout != nil {
		if ms := d.timeout(l.Table, l.Event); ms > 0 {
			view.TimeoutMs = ms
		}
	}
	return Delivery{
		Event: l.Event, Function: l.Function, View: view, Depth: l.Depth,
		DeliveryID: l.DeliveryID, Body: l.Payload,
		Schema: l.Schema, Table: l.Table, Operation: l.Operation,
	}
}
