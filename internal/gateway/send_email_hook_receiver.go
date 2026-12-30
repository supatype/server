// Send-email hook receiver (POST /internal/v0hooks/send-email).
//
// The auth service is configured with SUPATYPE_HOOK_SEND_EMAIL_ENABLED=true, SUPATYPE_HOOK_SEND_EMAIL_URI
// pointing at this path (or any HTTPS URL for an Edge Function), and SUPATYPE_HOOK_SEND_EMAIL_SECRETS
// matching Standard Webhooks v1 symmetric secrets (same format as outbound hooks). The auth service then
// POSTs the payload to that URI instead of calling the mailer directly; this handler verifies the
// signature and runs DeliverInboundSendEmailHook (same templated path as direct sends).
//
// In local dev, supatype.config.ts `email.send_email_hook` wires these env vars; optional
// `send_email_hook_uri` / `send_email_hook_secrets` override defaults.
package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/reloader"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
)

const sendEmailHookMaxBody = 200 * 1024

// sendEmailDeliverer is as much of the auth service as this receiver uses: its
// current hook settings, and templating and sending the mail, the same path a
// direct send takes.
type sendEmailDeliverer interface {
	SendEmailHook() conf.ExtensibilityPointConfiguration
	DeliverInboundSendEmailHook(r *http.Request, in *v0hooks.SendEmailInput) error
}

// newSendEmailHookReceiver serves the auth service ah holds at the time of each
// request, so a reload that turns the hook on or off, or changes its secrets,
// applies to the next delivery.
func newSendEmailHookReceiver(ah *reloader.AtomicHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := ah.LoadHandler().(sendEmailDeliverer)
		if !ok {
			logrus.Error("send-email hook: the served handler cannot deliver mail")
			http.Error(w, "misconfigured server", http.StatusInternalServerError)
			return
		}
		hook := a.SendEmailHook()
		if !hook.Enabled || len(hook.HTTPHookSecrets) == 0 {
			http.NotFound(w, r)
			return
		}
		in, ok := readSendEmailHook(w, r, hook.HTTPHookSecrets)
		if !ok {
			return
		}
		if err := a.DeliverInboundSendEmailHook(r, in); err != nil {
			writeSendEmailHookError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// readSendEmailHook returns the signed payload of r. When it cannot, it has
// already answered the request.
func readSendEmailHook(w http.ResponseWriter, r *http.Request, secrets conf.HTTPHookSecrets) (*v0hooks.SendEmailInput, bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, false
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, sendEmailHookMaxBody+1))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return nil, false
	}
	if len(raw) > sendEmailHookMaxBody {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return nil, false
	}

	if err := verifySendEmailHookSignature(raw, r.Header, secrets); err != nil {
		logrus.WithError(err).Warn("send-email hook: signature verification failed")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}

	var in v0hooks.SendEmailInput
	if err := json.Unmarshal(raw, &in); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return nil, false
	}
	return &in, true
}

// writeSendEmailHookError passes on the auth service's own refusals and keeps
// everything else to the log.
func writeSendEmailHookError(w http.ResponseWriter, err error) {
	var herr *apierrors.HTTPError
	if errors.As(err, &herr) {
		http.Error(w, herr.Message, herr.HTTPStatus)
		return
	}
	logrus.WithError(err).Error("send-email hook: delivery failed")
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func verifySendEmailHookSignature(payload []byte, headers http.Header, secrets conf.HTTPHookSecrets) error {
	if len(secrets) == 0 {
		return errors.New("no webhook secrets configured")
	}
	var lastErr error
	for _, s := range secrets {
		// Checked here whatever the hook URI: startup only checks the secrets of an
		// HTTP hook, and a secret with no key would accept anybody's signature.
		if !conf.IsSymmetricHookSecret(s) {
			lastErr = errors.New("invalid secret format")
			continue
		}
		trimmed := strings.TrimPrefix(s, "v1,")
		wh, werr := standardwebhooks.NewWebhook(trimmed)
		if werr != nil {
			lastErr = werr
			continue
		}
		verr := wh.Verify(payload, headers)
		if verr == nil {
			return nil
		}
		lastErr = verr
	}
	// Every iteration either returned or recorded why it could not, so by here
	// there is always something to say.
	return lastErr
}
