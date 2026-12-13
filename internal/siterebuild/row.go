// Package siterebuild turns committed content changes into requests to rebuild the project's static
// sites. The change-log listener folds each batch into one pending row (fold.go); one leader replica
// decides when that row fires (decide.go, loop.go), sends it through an outbound.Sender with retries,
// and keeps the row's state until the deployment it asked for is live. D8 schedules a rebuild for the
// next future time a row becomes visible (visible.go). Studio, the CLI and the control plane reach the
// rows only through the routes in api.go.
package siterebuild

import (
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/proxy"
)

// Row statuses.
const (
	StatusPending    = "pending"
	StatusSending    = "sending"
	StatusSent       = "sent"
	StatusDeployed   = "deployed"
	StatusFailed     = "failed"
	StatusNoDeploy   = "no_deploy"
	StatusSuperseded = "superseded"
)

// Reasons a row was opened.
const (
	ReasonChanges   = "changes"
	ReasonScheduled = "scheduled"
	ReasonManual    = "manual"
)

// Row is one request to the build target, as the routes report it. Unset values are null.
type Row struct {
	ID                string                        `json:"id"`
	Status            string                        `json:"status"`
	Reason            string                        `json:"reason"`
	Sites             proxy.SiteSelector            `json:"sites"`
	Changes           map[string]changelog.OpCounts `json:"changes"`
	Scheduled         int                           `json:"scheduled"`
	FirstChangeAt     time.Time                     `json:"firstChangeAt"`
	LastChangeAt      time.Time                     `json:"lastChangeAt"`
	HeldUntil         *time.Time                    `json:"heldUntil"`
	Attempts          int                           `json:"attempts"`
	SentAt            *time.Time                    `json:"sentAt"`
	TargetStatus      *int                          `json:"targetStatus"`
	Error             *string                       `json:"error"`
	DeploymentVersion *string                       `json:"deploymentVersion"`
	DeployedAt        *time.Time                    `json:"deployedAt"`
	RequestedBy       *string                       `json:"requestedBy"`
	CreatedAt         time.Time                     `json:"createdAt"`

	// Manual and NextAttemptAt drive the loop and are not part of the route answer.
	Manual        bool       `json:"-"`
	NextAttemptAt *time.Time `json:"-"`
}

// rowColumns is the select list scanRow reads, in order.
const rowColumns = `id::text, status, reason, sites, changes, scheduled_hits, manual, first_change_at,
	last_change_at, held_until, attempts, next_attempt_at, sent_at, target_status, last_error,
	deployment_version, deployed_at, requested_by, created_at`

// scanRow reads one row selected with rowColumns. Times are returned in UTC.
func scanRow(r pgx.Row) (*Row, error) {
	var row Row
	err := r.Scan(&row.ID, &row.Status, &row.Reason, &row.Sites, &row.Changes, &row.Scheduled, &row.Manual,
		&row.FirstChangeAt, &row.LastChangeAt, &row.HeldUntil, &row.Attempts, &row.NextAttemptAt, &row.SentAt,
		&row.TargetStatus, &row.Error, &row.DeploymentVersion, &row.DeployedAt, &row.RequestedBy, &row.CreatedAt)
	if err != nil {
		return nil, err
	}
	row.normalise()
	return &row, nil
}

func (r *Row) normalise() {
	r.FirstChangeAt, r.LastChangeAt, r.CreatedAt = r.FirstChangeAt.UTC(), r.LastChangeAt.UTC(), r.CreatedAt.UTC()
	for _, t := range []**time.Time{&r.HeldUntil, &r.NextAttemptAt, &r.SentAt, &r.DeployedAt} {
		if *t != nil {
			utc := (*t).UTC()
			*t = &utc
		}
	}
	if r.Changes == nil {
		r.Changes = map[string]changelog.OpCounts{}
	}
}

// State is the trigger's own state: where the fold stands, and whether sending is paused.
type State struct {
	FoldedThroughLSN    string
	ConsecutiveFailures int
	PausedAt            *time.Time
	// PausedTarget is the hash of the target the trigger paused against, empty when unknown.
	PausedTarget  *string
	NextVisibleAt *time.Time
}

// PauseAfter is how many sends in a row may fail before the trigger pauses itself.
const PauseAfter = 5

// Timings of the debounce (D4) and the rest of the loop, constants as decided (Q10).
const (
	Quiet         = 30 * time.Second
	Cap           = 5 * time.Minute
	NoDeployAfter = 30 * time.Minute
	Window        = time.Hour
	KeepRows      = 200
)

// Retry waits between the four attempts, so they fall 30 seconds, 2 minutes and 10 minutes after the
// first.
var retryWaits = []time.Duration{30 * time.Second, 90 * time.Second, 8 * time.Minute}

// MaxAttempts is the attempts one row gets.
var MaxAttempts = len(retryWaits) + 1
