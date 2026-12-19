// Package outbound makes one attempt to deliver a signed request to a target outside the project,
// and says how it went. The caller owns the retry schedule and the state. Content rebuilds use it
// first; general webhooks are meant to reuse it (decision D6).
//
// Two senders share the interface. Direct sends from this process, reading secrets at the moment of
// use. ControlPlane asks the Cloud control plane to send, so a Cloud gateway keeps no target secret
// and needs no internet egress.
package outbound

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Outcome is how one attempt ended.
type Outcome string

const (
	// Delivered: the target accepted the request.
	Delivered Outcome = "delivered"
	// Retry: a failure that may pass, such as a timeout, a 429 or a 5xx.
	Retry Outcome = "retry"
	// Final: the target answered in a way another attempt will not change.
	Final Outcome = "final"
)

// AttemptTimeout bounds one attempt. Redirects are not followed.
const AttemptTimeout = 10 * time.Second

// MaxRetryAfter is the longest a target's Retry-After is honoured. A longer one is ignored and the
// caller's own schedule applies.
const MaxRetryAfter = 10 * time.Minute

// Delivery is one attempt. ID is the idempotency key and stays the same across attempts. Event,
// when set, is sent as X-Supatype-Event for schema-declared record webhooks.
type Delivery struct {
	ID      string
	Attempt int
	Event   string
	Body    []byte
}

// Result is what one attempt came to. Status is the target's HTTP status, zero when it never answered.
// BuildID is the Cloud build a supatype target enqueued.
type Result struct {
	Outcome    Outcome
	Status     int
	RetryAfter time.Duration
	Reason     string
	BuildID    string
}

// Sender makes one attempt. The caller owns the retry schedule and the state.
type Sender interface {
	Send(ctx context.Context, d Delivery) Result
}

// Classify turns a target's answer into a Result: 2xx delivered; 408, 429 and 5xx retried; anything
// else, a redirect included, final. A 429's Retry-After is kept when it is no longer than
// MaxRetryAfter.
func Classify(status int, header http.Header, now time.Time) Result {
	res := Result{Status: status}
	switch {
	case status >= 200 && status < 300:
		res.Outcome = Delivered
	case status == http.StatusRequestTimeout, status == http.StatusTooManyRequests, status >= 500:
		res.Outcome = Retry
		res.Reason = "the target answered " + strconv.Itoa(status)
		if status == http.StatusTooManyRequests {
			res.RetryAfter = parseRetryAfter(header.Get("Retry-After"), now)
		}
	default:
		res.Outcome = Final
		res.Reason = "the target answered " + strconv.Itoa(status)
	}
	return res
}

// parseRetryAfter reads delay-seconds or an HTTP date, and returns zero for anything unreadable or
// past MaxRetryAfter.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	var wait time.Duration
	if secs, err := strconv.Atoi(value); err == nil {
		wait = time.Duration(secs) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		wait = at.Sub(now)
	}
	if wait <= 0 || wait > MaxRetryAfter {
		return 0
	}
	return wait
}
