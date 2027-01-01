package proxy

import "time"

// RouteLimits are the plan limits the control plane writes into a project's tenant config. Every
// field is optional: absent or zero means "no limit from this source", which leaves the server's own
// default in force, so self-host and a tenant config from before this existed behave as they did.
type RouteLimits struct {
	// FunctionsTimeoutMS is how long a whole function call may last, headers and body (a stream
	// included), in milliseconds. A call still running at that point is cut.
	FunctionsTimeoutMS int64 `json:"functions_timeout_ms,omitempty"`

	// FunctionsFirstByteMS is how long a function has to start answering, in milliseconds. A call
	// whose response headers have not arrived by then is answered 504 function_timeout.
	FunctionsFirstByteMS int64 `json:"functions_first_byte_ms,omitempty"`

	// SiteRebuildsPerHour is how many content rebuild requests the project may send in an hour. A
	// rebuild over it is held until one falls out of the window, never dropped. Zero means no limit,
	// which is how a self-hosted project runs.
	SiteRebuildsPerHour int `json:"site_rebuilds_per_hour,omitempty"`

	// JobRunRetentionDays is how many days of timed-job run history the project keeps. Zero means the
	// server's own default applies.
	JobRunRetentionDays int `json:"job_run_retention_days,omitempty"`

	// WebhookDeliveryRetentionDays is how many days of webhook delivery history the project keeps.
	// Zero means the server's own default applies.
	WebhookDeliveryRetentionDays int `json:"webhook_delivery_retention_days,omitempty"`

	// EmailDeliveryRetentionDays is how many days of sent emails the project keeps. Zero means the
	// server's own default applies.
	EmailDeliveryRetentionDays int `json:"email_delivery_retention_days,omitempty"`

	// EmailsPerHour is how many emails record changes may send in an hour. Zero means the server's own
	// default applies.
	EmailsPerHour int `json:"emails_per_hour,omitempty"`
}

// FunctionsTimeout is the whole-call deadline, or zero for none.
func (l *RouteLimits) FunctionsTimeout() time.Duration {
	if l == nil || l.FunctionsTimeoutMS <= 0 {
		return 0
	}
	return time.Duration(l.FunctionsTimeoutMS) * time.Millisecond
}

// FunctionsFirstByte is the time a function has to start answering, or zero for the server default.
func (l *RouteLimits) FunctionsFirstByte() time.Duration {
	if l == nil || l.FunctionsFirstByteMS <= 0 {
		return 0
	}
	return time.Duration(l.FunctionsFirstByteMS) * time.Millisecond
}

// cloneLimits is a copy, so one tenant's reload cannot write into another's.
func cloneLimits(l *RouteLimits) *RouteLimits {
	if l == nil {
		return nil
	}
	c := *l
	return &c
}

// SiteRebuildLimit is the hourly cap on content rebuild requests, or zero for none.
func (l *RouteLimits) SiteRebuildLimit() int {
	if l == nil || l.SiteRebuildsPerHour < 0 {
		return 0
	}
	return l.SiteRebuildsPerHour
}

// JobRunRetention returns the configured job run retention, or zero when the plan set none.
func (l *RouteLimits) JobRunRetention() int {
	if l == nil || l.JobRunRetentionDays <= 0 {
		return 0
	}
	return l.JobRunRetentionDays
}

// WebhookDeliveryRetention returns the configured webhook delivery retention, or zero when none.
func (l *RouteLimits) WebhookDeliveryRetention() int {
	if l == nil || l.WebhookDeliveryRetentionDays <= 0 {
		return 0
	}
	return l.WebhookDeliveryRetentionDays
}
