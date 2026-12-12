package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/txwrite"
)

// maxRuleErrorBody is the most of a PostgREST error the REST mount reads to look for a write rule.
const maxRuleErrorBody = 8 << 10

// withWriteRuleAnswers makes a write rule's error from PostgREST (a stale save, a column fixed after
// create) the answer the nested route gives: the status and body of Write-Rules-And-Aggregate-Versions-Plan
// section 8.8, decided by the code in the error's DETAIL. A PostgREST that honours the engine's PT409
// already answers 409, but one that does not answers 400 or 500, and the body is PostgREST's own either way.
// It runs after any rewrite already set, so the read-only refusal still wins.
func withWriteRuleAnswers() func(*proxy.ProxyOpts) {
	return func(o *proxy.ProxyOpts) {
		prev := o.ModifyResponse
		o.ModifyResponse = func(resp *http.Response) error {
			if prev != nil {
				if err := prev(resp); err != nil {
					return err
				}
			}
			return rewriteWriteRule(resp)
		}
	}
}

// rewriteWriteRule replaces a PostgREST error that carries a write rule's DETAIL, and leaves every other
// response as it is.
func rewriteWriteRule(resp *http.Response) error {
	if !isRuleCandidate(resp) {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRuleErrorBody+1))
	resp.Body = readAndClose{Reader: io.MultiReader(bytes.NewReader(raw), resp.Body), Closer: resp.Body}
	if err != nil || len(raw) > maxRuleErrorBody {
		return err
	}
	var e struct {
		Message string `json:"message"`
		Details string `json:"details"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return nil
	}
	rule, ok := txwrite.ParseRuleDetail(e.Details)
	if !ok {
		return nil
	}
	return replaceResponse(resp, rule.Error("", e.Message))
}

// isRuleCandidate is a failed write answered with plain JSON, the only response that can hold one.
func isRuleCandidate(resp *http.Response) bool {
	if resp.Request == nil || resp.Request.Method == http.MethodGet || resp.Request.Method == http.MethodHead {
		return false
	}
	return resp.StatusCode >= http.StatusBadRequest && resp.Header.Get("Content-Encoding") == "" &&
		strings.Contains(resp.Header.Get("Content-Type"), "json")
}

// replaceResponse swaps the response for the write rule's answer.
func replaceResponse(resp *http.Response, e *txwrite.Error) error {
	// A map of strings always marshals.
	body, _ := json.Marshal(e.RuleBody())
	if err := resp.Body.Close(); err != nil {
		return err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.StatusCode = e.Status
	resp.Status = strconv.Itoa(e.Status) + " " + http.StatusText(e.Status)
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

// readAndClose reads from one source and closes another.
type readAndClose struct {
	io.Reader
	io.Closer
}
