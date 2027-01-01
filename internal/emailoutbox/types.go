// Package emailoutbox sends the emails a schema declares. It turns committed row changes into queued
// emails, draws each from its published design, sends it through the project's own mail account with
// retries, and keeps what happened for Studio.
//
// An email is queued before the change log moves past the change, so a server that stops in between
// loses nothing. A server that stops between sending an email and writing that down sends it again:
// Resend drops the second one by its idempotency key, and SMTP and SES cannot.
package emailoutbox

import (
	"encoding/json"
	"errors"
	"time"
)

// Statuses of an email. Pending, sending, retrying and waiting are still on their way, the rest are
// finished.
const (
	StatusPending  = "pending"
	StatusSending  = "sending"
	StatusRetrying = "retrying"
	// StatusWaiting is an email past the project's hourly limit. It goes out by itself, oldest first,
	// as the hour frees up, and a person can send it sooner.
	StatusWaiting = "waiting"
	StatusSent    = "sent"
	StatusFailed  = "failed"
	// StatusHeld is an email its address already got too often that day. A person can still send it.
	StatusHeld = "held"
	// StatusRecorded is an email this server may not send, such as in a preview or in local work.
	StatusRecorded = "recorded"
)

// ToOnePersonPerDay is how many times one email is sent to one address in a day when it sets no number
// of its own. A public form can make a record with any address, and this keeps it from filling a
// stranger's inbox. A fixed address is the owner's own choice and has no limit unless the email sets one.
const ToOnePersonPerDay = 5

// Errors the admin API answers with.
var (
	ErrNotFound = errors.New("no such email")
	ErrOnItsWay = errors.New("this email is already on its way")
)

// errChanged is that an email is no longer as it was read, so what was worked out for it is dropped.
var errChanged = errors.New("the email changed meanwhile")

// abandonedAfter is how long an email may be at sending. It is longer than one send can take, so that a
// new leader does not send what the last one is still sending.
const abandonedAfter = 2 * time.Minute

// Email is one email a record change asked for.
type Email struct {
	ID    string `json:"id"`
	Seq   int64  `json:"seq"`
	Name  string `json:"name"`
	Model string `json:"model"`
	Table string `json:"table"`
	Event string `json:"event"`
	// Record is the primary key of the record it is about.
	Record        json.RawMessage `json:"record"`
	Recipient     *string         `json:"recipient"`
	Status        string          `json:"status"`
	Subject       *string         `json:"subject"`
	DesignVersion *int            `json:"designVersion"`
	Attempts      int             `json:"attempts"`
	OccurredAt    time.Time       `json:"occurredAt"`
	NextAttemptAt *time.Time      `json:"nextAttemptAt"`
	SentAt        *time.Time      `json:"sentAt"`
	FinishedAt    *time.Time      `json:"finishedAt"`
	// Reason says why it was not sent, in words for the project's owner.
	Reason *string `json:"reason"`

	details       map[string]string
	approved      bool
	cycle         int
	cycleAttempts int
	html, plain   *string
}

// pastLimits says that the limits do not apply: the email was tried already, or a person asked for it.
func (e *Email) pastLimits() bool { return e.approved || e.cycleAttempts > 0 }

// takesPlace is how many places in the hour the email takes: one once it was tried, until it fails.
func (e *Email) takesPlace() int {
	switch e.Status {
	case StatusSent, StatusSending, StatusRetrying:
		return 1
	}
	return 0
}

// Detail is one email with what was written in it and every attempt.
type Detail struct {
	Email
	HTML       *string   `json:"html"`
	Text       *string   `json:"text"`
	ProviderID *string   `json:"providerId"`
	AttemptLog []Attempt `json:"attemptLog"`
}

// Hour is where the project stands against its hourly limit.
type Hour struct {
	// Limit is how many emails it may send in an hour. Zero means any number.
	Limit int `json:"limit"`
	Sent  int `json:"sent"`
	// Retrying is how many the mail account did not take yet. Each takes a place in the hour.
	Retrying int `json:"retrying"`
	// Waiting is how many emails go out by themselves once there is room.
	Waiting int `json:"waiting"`
	// RoomAt is when the next one can go. It is nil while there is room now, and when every place is
	// taken by an email being tried again.
	RoomAt *time.Time `json:"roomAt"`
}

// Attempt is one try at sending one email.
type Attempt struct {
	Attempt    int       `json:"attempt"`
	Outcome    string    `json:"outcome"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt"`
	Reason     *string   `json:"reason"`
}

// seed is one new email to queue.
type seed struct {
	id, eventID, name, model, table, event string
	record                                 map[string]json.RawMessage
	details                                map[string]string
	recipient                              *string
}
