package schedules

import (
	"context"
	"slices"
	"strconv"
	"time"
)

// taken is what one batch received. started is when the first of it was asked for, so the hold is
// counted from no later than it began.
type taken struct {
	messages, oversize []Message
	bytes              int
	started            time.Time
}

func (t *taken) count() int { return len(t.messages) + len(t.oversize) }

func (t *taken) add(messages []Message) {
	for _, m := range messages {
		if m.Oversize {
			t.oversize = append(t.oversize, m)
			continue
		}
		t.messages = append(t.messages, m)
		t.bytes += len(m.Message)
	}
}

// room is how many more messages may be asked for at once: no more than fit in one call if each is
// as large as queues.send takes. Zero ends the batch.
func (t *taken) room(batch int, large bool) int {
	left := maxBatchBytes - t.bytes
	if t.bytes > 0 && left < maxSentBytes {
		return 0
	}
	if large {
		return min(batch-t.count(), 1)
	}
	return min(batch-t.count(), max(1, left/maxSentBytes))
}

// take receives up to a batch, a few messages at a time, so that no more than one call's worth is
// held in memory.
func (d *dispatcher) take(q Queue, member string) taken {
	got := taken{started: d.now()}
	ctx, cancel := context.WithTimeout(d.batches, queueCallTimeout)
	defer cancel()
	for n := got.room(q.Handler.Batch, d.isLarge(q.Name)); n > 0; n = got.room(q.Handler.Batch, d.isLarge(q.Name)) {
		messages, err := d.store.Receive(ctx, q.Name, member, n)
		if err != nil {
			d.receiveFailed(ctx, q.Name, err)
			break
		}
		got.add(messages)
		d.noteLarge(q.Name, messages)
		if len(messages) < n {
			break
		}
	}
	return got
}

func (d *dispatcher) isLarge(queue string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.large[queue]
}

// noteLarge remembers a queue that has held a message past the send limit: it is then asked for one
// message at a time, so that no receive can bring in several of them.
func (d *dispatcher) noteLarge(queue string, messages []Message) {
	if slices.ContainsFunc(messages, func(m Message) bool { return m.Oversize || len(m.Message) > maxSentBytes }) {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.large[queue] = true
	}
}

// splitByBytes cuts messages into parts of at most maxBatchBytes, each of at least one message.
func splitByBytes(messages []Message) [][]Message {
	var parts [][]Message
	from, size := 0, 0
	for i, m := range messages {
		if i > from && size+len(m.Message) > maxBatchBytes {
			parts = append(parts, messages[from:i])
			from, size = i, 0
		}
		size += len(m.Message)
	}
	if from < len(messages) {
		parts = append(parts, messages[from:])
	}
	return parts
}

// deadLetterOversize moves messages too large for any call to the dead letters. Retrying one would
// only meet the same limit.
func (d *dispatcher) deadLetterOversize(q Queue, member string, got taken) {
	if len(got.oversize) == 0 {
		return
	}
	detail := detailOf(got.oversize)
	reason := "the message is larger than " + strconv.Itoa(maxBatchBytes) + " bytes and was not sent to the handler"
	acks := make([]Ack, len(detail.IDs))
	for i, id := range detail.IDs {
		acks[i] = Ack{ID: id, Kind: kindDead, Reason: reason}
	}
	run := d.startRun(q)
	unsettled, err := d.settle(q, member, acks, newHolding(detail.IDs, got.started.Add(q.Visibility)))
	if err != nil {
		run.finish(Result{Outcome: OutcomeError, Reason: settleReason(err)}, detail)
		return
	}
	d.count(q.Name, detail, acks, unsettled)
	run.finish(Result{Outcome: OutcomeError, Reason: reason}, detail)
}
