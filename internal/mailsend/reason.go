package mailsend

import (
	"context"
	"errors"
	"net"
	"strings"
	"unicode"
)

// maxMessage is how much of a provider's own message a reason keeps.
const maxMessage = 200

// unanswered says why a provider gave no answer, without the error's own text, which can name
// internal hosts and addresses.
func unanswered(ctx context.Context, err error, who string) string {
	var timeout net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return who + " did not answer in time"
	}
	return who + " could not be reached"
}

// answered joins what happened to a provider's short message, with secrets hidden. Secrets are
// removed before trimming, so that a cut cannot leave part of one behind.
func answered(what, message string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[hidden]")
		}
	}
	message = strings.Join(strings.FieldsFunc(message, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	if runes := []rune(message); len(runes) > maxMessage {
		message = string(runes[:maxMessage]) + "..."
	}
	if message == "" {
		return what
	}
	return what + ": " + message
}
