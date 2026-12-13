package outbound

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/supatype/server/internal/platform/controlplane"
)

// controlPlaneTimeout covers the control plane's own attempt (AttemptTimeout) and the hop to it.
const controlPlaneTimeout = AttemptTimeout + 10*time.Second

// ControlPlane asks the Cloud control plane to send. The control plane reads the target and its
// secrets from its own copy for this environment; this side never holds either, and never gives it
// a URL to call.
type ControlPlane struct {
	// BaseURL is the control plane's address (SUPATYPE_SITE_SOURCE_URL).
	BaseURL string
	// TenantID is this project's id as the control plane's internal routes name it.
	TenantID string
	// Secret signs the call, as the gateway's other internal calls are signed.
	Secret string
	// HTTP replaces the default client, for tests.
	HTTP *http.Client
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
}

type controlPlaneRequest struct {
	RebuildID string          `json:"rebuildId"`
	Attempt   int             `json:"attempt"`
	Payload   json.RawMessage `json:"payload"`
}

type controlPlaneAnswer struct {
	Data struct {
		Outcome           Outcome `json:"outcome"`
		Status            int     `json:"status"`
		RetryAfterSeconds int     `json:"retryAfterSeconds"`
		Reason            string  `json:"reason"`
	} `json:"data"`
}

// Send makes one attempt through the control plane. The signature covers the body's hash as well as
// the time, method and path, so a captured request cannot be replayed with another body.
func (c *ControlPlane) Send(ctx context.Context, d Delivery) Result {
	body, err := json.Marshal(controlPlaneRequest{RebuildID: d.ID, Attempt: d.Attempt, Payload: d.Body})
	if err != nil {
		return Result{Outcome: Final, Reason: err.Error()}
	}
	path := "/internal/site-rebuilds/" + url.PathEscape(c.TenantID) + "/send"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return Result{Outcome: Final, Reason: err.Error()}
	}
	stamp, sig, bodyHash := controlplane.SignWithBody(c.Secret, http.MethodPost, path, body, c.now())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(controlplane.BodyHashHeader, bodyHash)
	req.Header.Set("X-Supatype-Internal-Ts", stamp)
	req.Header.Set("X-Supatype-Internal-Sig", sig)
	return c.exchange(req)
}

func (c *ControlPlane) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *ControlPlane) exchange(req *http.Request) Result {
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: controlPlaneTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return failedAttempt(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		// The control plane's own refusal (401, 400, 409, 422) is final; a 429 or 5xx may pass.
		res := Classify(resp.StatusCode, resp.Header, c.now())
		res.Reason = fmt.Sprintf("the control plane answered %d", resp.StatusCode)
		return res
	}
	return readAnswer(raw)
}

// readAnswer reads the control plane's verdict on the attempt it made.
func readAnswer(raw []byte) Result {
	var answer controlPlaneAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return Result{Outcome: Retry, Reason: "the control plane's answer was not readable"}
	}
	data := answer.Data
	switch data.Outcome {
	case Delivered, Retry, Final:
	default:
		return Result{Outcome: Retry, Reason: "the control plane's answer named no outcome"}
	}
	wait := time.Duration(data.RetryAfterSeconds) * time.Second
	if wait < 0 || wait > MaxRetryAfter {
		wait = 0
	}
	return Result{Outcome: data.Outcome, Status: data.Status, RetryAfter: wait, Reason: data.Reason}
}
