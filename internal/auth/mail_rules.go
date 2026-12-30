package auth

import (
	"errors"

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

// requireAuthorizedEmail refuses an address the authorized list does not name.
// An empty list allows every address.
func (a *API) requireAuthorizedEmail(email string) error {
	if a.checkEmailAddressAuthorization(email) {
		return nil
	}
	return apierrors.NewBadRequestError(apierrors.ErrorCodeEmailAddressNotAuthorized, "Email address %q cannot be used as it is not authorized", email)
}

// requireAuthorizedRecipients applies the authorized list to every address the
// email would be delivered to.
func (a *API) requireAuthorizedRecipients(u *models.User, params sendEmailParams) error {
	for _, to := range a.mailRecipients(u, params) {
		if to == "" {
			continue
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
