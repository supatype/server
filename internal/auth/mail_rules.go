package auth

import (
	"errors"
	"regexp"

	"github.com/supatype/server/internal/auth/apierrors"
	mail "github.com/supatype/server/internal/auth/mailer"
	"github.com/supatype/server/internal/auth/models"
)

// mailRecipients lists the addresses that an email of this kind is delivered to.
func (a *API) mailRecipients(u *models.User, params sendEmailParams) []string {
	switch params.emailActionType {
	case mail.EmailChangeVerification:
		if a.config.Mailer.SecureEmailChangeEnabled {
			return []string{u.EmailChange, u.GetEmail()}
		}
		return []string{u.EmailChange}
	case mail.EmailChangedNotification:
		return []string{params.oldEmail}
	default:
		return []string{u.GetEmail()}
	}
}

var emailLabelPattern = regexp.MustCompile("[+][^@]+@")

// checkEmailAddressAuthorization reports whether the authorized list names
// email, either as written or without its +label. An empty list names everyone.
func (a *API) checkEmailAddressAuthorization(email string) bool {
	authorized := a.config.External.Email.AuthorizedAddresses
	if len(authorized) == 0 {
		return true
	}
	unlabelled := emailLabelPattern.ReplaceAllString(email, "@")
	for _, entry := range authorized {
		if asciiEqualFold(email, entry) || asciiEqualFold(unlabelled, entry) {
			return true
		}
	}
	return false
}

// asciiEqualFold ignores the case of ASCII letters only. Unicode folding would
// also match characters that only resemble them, such as the Kelvin sign and k.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	lower := func(c byte) byte {
		if 'A' <= c && c <= 'Z' {
			return c + ('a' - 'A')
		}
		return c
	}
	for i := 0; i < len(a); i++ {
		if lower(a[i]) != lower(b[i]) {
			return false
		}
	}
	return true
}

func notAuthorizedError(email string) error {
	return apierrors.NewBadRequestError(apierrors.ErrorCodeEmailAddressNotAuthorized, "Email address %q cannot be used as it is not authorized", email)
}

// requireAuthorizedEmail refuses an address the authorized list does not name.
// An empty list allows every address.
func (a *API) requireAuthorizedEmail(email string) error {
	if a.checkEmailAddressAuthorization(email) {
		return nil
	}
	return notAuthorizedError(email)
}

// requireAuthorizedRecipients applies the authorized list to every address the
// email would be delivered to. With a list in place each one must also be a
// single well formed address, so that a mail provider cannot read a second
// recipient out of it.
func (a *API) requireAuthorizedRecipients(u *models.User, params sendEmailParams) error {
	listed := len(a.config.External.Email.AuthorizedAddresses) > 0
	for _, to := range a.mailRecipients(u, params) {
		if to == "" {
			continue
		}
		if listed {
			if _, err := a.validateEmail(to); err != nil {
				return notAuthorizedError(to)
			}
		}
		if err := a.requireAuthorizedEmail(to); err != nil {
			return err
		}
	}
	return nil
}

func isEmailNotAuthorized(err error) bool {
	var herr *apierrors.HTTPError
	return errors.As(err, &herr) && herr.ErrorCode == string(apierrors.ErrorCodeEmailAddressNotAuthorized)
}
