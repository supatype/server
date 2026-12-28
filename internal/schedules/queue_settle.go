package schedules

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
)

// settle applies the acks, trying again until the hold's deadline. Renewing goes on meanwhile and
// moves that deadline, so the trying is bounded too. An after or a reason the database refuses as
// data would lose every ack with it, so the afters are dropped and backoff applies.
func (d *dispatcher) settle(q Queue, member string, acks []Ack, held *holding) ([]Unsettled, error) {
	limit := d.now().Add(max(2*q.Visibility, time.Minute))
	// lost is a try the database may have applied without its answer arriving.
	lost := false
	for attempt := 0; ; {
		ctx, cancel := context.WithTimeout(d.batches, queueCallTimeout)
		unsettled, err := d.store.Settle(ctx, q.Name, member, acks)
		cancel()
		if err == nil {
			if lost {
				unsettled = d.appliedBefore(q.Name, unsettled)
			}
			return unsettled, nil
		}
		var answered *pgconn.PgError
		lost = lost || !errors.As(err, &answered)
		if isDataError(err) && dropAfters(acks) {
			continue
		}
		wait := d.settleDelays[min(attempt, len(d.settleDelays)-1)]
		next := d.now().Add(wait)
		if next.After(held.deadline()) || next.After(limit) {
			return nil, err
		}
		select {
		case <-d.batches.Done():
			return nil, err
		case <-time.After(wait):
		}
		attempt++
	}
}

// notHeld is pg_topics's refusal of an ack for a record the member no longer holds.
const notHeld = "this member does not hold the record"

// appliedBefore drops the refusals that only say an earlier try went through: the retries stop at the
// hold's deadline, so nobody else can have taken the messages.
func (d *dispatcher) appliedBefore(queue string, unsettled []Unsettled) []Unsettled {
	left := slices.DeleteFunc(slices.Clone(unsettled), func(u Unsettled) bool { return u.Error == notHeld })
	if len(left) < len(unsettled) {
		d.log.WithField("queue", queue).Info("queue handlers: a settle's reply was lost; its retry found it done")
	}
	return left
}

// capDelays caps each retry's after at the queue's hold limit. One that is not a delay is dropped, so
// that message alone is retried with backoff. One that could not be read is left to settle.
func (d *dispatcher) capDelays(q Queue, acks []Ack) {
	ctx, cancel := context.WithTimeout(d.batches, queueCallTimeout)
	defer cancel()
	for i := range acks {
		if acks[i].After == "" {
			continue
		}
		delay, ok, err := d.store.Delay(ctx, acks[i].After, q.Hold)
		if err != nil {
			d.log.WithError(err).WithField("queue", q.Name).Warn("queue handlers: could not read a delay")
			return
		}
		if !ok {
			d.log.WithFields(logrus.Fields{"queue": q.Name, "id": acks[i].ID}).
				Warn("queue handlers: the function asked for a delay that is not one, so backoff applies")
		}
		acks[i].After = delay
	}
}

// isDataError is Postgres's class 22: a value it could not take.
func isDataError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "22")
}

// dropAfters clears every after, and reports whether there was one.
func dropAfters(acks []Ack) bool {
	had := false
	for i := range acks {
		had = had || acks[i].After != ""
		acks[i].After = ""
	}
	return had
}

// settleReason is what history keeps of a failed settle: the SQLSTATE and never the message, which
// can quote what the function answered.
func settleReason(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return "could not settle the batch (SQLSTATE " + pgErr.Code + ")"
	}
	return "could not settle the batch"
}

// count adds up what settle applied.
func (d *dispatcher) count(queue string, detail *RunDetail, acks []Ack, unsettled []Unsettled) {
	refused := make(map[string]bool, len(unsettled))
	for _, u := range unsettled {
		refused[u.ID] = true
		d.log.WithFields(logrus.Fields{"queue": queue, "id": u.ID, "reason": u.Error}).
			Warn("queue handlers: a message could not be settled")
	}
	for _, ack := range acks {
		if refused[ack.ID] {
			continue
		}
		switch ack.Kind {
		case kindAck:
			detail.Acked++
		case kindRetry:
			detail.Retried++
		case kindDead:
			detail.Dead++
		}
	}
}
