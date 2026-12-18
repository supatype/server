// Package webhooks delivers the schema-declared outbound webhooks: it turns committed row changes
// into durable deliveries, sends them through the signed outbound sender with retries and backoff,
// and exposes the delivery history to Studio and the pull API.
package webhooks

import (
	"context"
	"encoding/json"
	"time"

	"github.com/supatype/server/internal/outbound"
)

// Delivery statuses.
const (
	StatusPending   = "pending"
	StatusSending   = "sending"
	StatusRetrying  = "retrying"
	StatusDelivered = "delivered"
	StatusFailed    = "failed"
)

// Events a declaration can listen for, matching the schema vocabulary.
const (
	EventCreate = "create"
	EventUpdate = "update"
	EventDelete = "delete"
)

// MaxAttempts is how many attempts one automatic delivery cycle makes.
const MaxAttempts = 5

// retryWaits are the delays between the five attempts: after attempt 1, 2, 3 and 4.
var retryWaits = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour}

// Sender makes one signed attempt. Production uses outbound.SignedWebhook; tests substitute a fake.
type Sender interface {
	Send(ctx context.Context, del outbound.Delivery, address string, key []byte) outbound.Result
}

// Delivery is one stored webhook delivery, as the API returns it.
type Delivery struct {
	ID             string          `json:"id"`
	Seq            int64           `json:"seq"`
	EventID        string          `json:"eventId"`
	Webhook        string          `json:"webhook"`
	Model          string          `json:"model"`
	Table          string          `json:"table"`
	Event          string          `json:"event"`
	Status         string          `json:"status"`
	Payload        json.RawMessage `json:"payload"`
	Attempts       int             `json:"attempts"`
	CycleAttempts  int             `json:"cycleAttempts"`
	OccurredAt     time.Time       `json:"occurredAt"`
	CreatedAt      time.Time       `json:"createdAt"`
	NextAttemptAt  *time.Time      `json:"nextAttemptAt"`
	LastAttemptAt  *time.Time      `json:"lastAttemptAt"`
	FinishedAt     *time.Time      `json:"finishedAt"`
	ResponseStatus *int            `json:"responseStatus,omitempty"`
	Error          string          `json:"error,omitempty"`
	AttemptLog     []Attempt       `json:"attemptLog"`
}

// Attempt is one HTTP attempt of one delivery.
type Attempt struct {
	ID             int64     `json:"id"`
	AttemptNumber  int       `json:"attemptNumber"`
	Status         string    `json:"status"`
	StartedAt      time.Time `json:"startedAt"`
	FinishedAt     time.Time `json:"finishedAt"`
	DurationMs     int64     `json:"durationMs"`
	ResponseStatus *int      `json:"responseStatus,omitempty"`
	Error          string    `json:"error,omitempty"`
}

// DeliverySeed is one new delivery to insert during a change-log fold.
type DeliverySeed struct {
	ID         string
	EventID    string
	Webhook    string
	Model      string
	Table      string
	Event      string
	Payload    json.RawMessage
	OccurredAt time.Time
}

// WebhookInfo describes one schema-declared webhook in the admin list.
type WebhookInfo struct {
	Name          string   `json:"name"`
	Model         string   `json:"model"`
	Table         string   `json:"table"`
	Events        []string `json:"events"`
	URL           string   `json:"url,omitempty"`
	URLFromEnv    string   `json:"urlFromEnv,omitempty"`
	SecretFromEnv string   `json:"secretFromEnv,omitempty"`
}

// Listing is the webhook admin list.
type Listing struct {
	Webhooks []WebhookInfo `json:"webhooks"`
}
