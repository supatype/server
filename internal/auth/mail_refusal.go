package auth

import (
	"errors"
	"net/textproto"
	"strings"
)

// refusalCodes are the permanent SMTP replies a server gives for an address it will not deliver to:
// 550 mailbox unavailable, 551 user not local, 553 mailbox name not allowed, 554 transaction failed.
// The authentication replies (530, 534, 535) and the transient 4xx replies are not among them.
var refusalCodes = map[int]bool{550: true, 551: true, 553: true, 554: true}

// recipientHints are what a refusal of the recipient says. A permanent reply that names none of them
// can as well be the sender or the account being refused, which is the project's problem, not the
// person's, so it stays an internal error.
var recipientHints = []string{
	"recipient", "`to`", "to field", "mailbox", "user unknown", "no such user", "unknown user", "does not exist",
}

// refusedRecipient reports whether err is the mail provider permanently refusing the address the email
// was addressed to. Anything else, including timeouts, 4xx replies, authentication failures and
// refusals that do not name the recipient, is not.
func refusedRecipient(err error) bool {
	var smtpErr *textproto.Error
	if !errors.As(err, &smtpErr) || !refusalCodes[smtpErr.Code] {
		return false
	}
	msg := strings.ToLower(smtpErr.Msg)
	for _, hint := range recipientHints {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}
