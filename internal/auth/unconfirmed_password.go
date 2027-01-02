package auth

import (
	"context"
	"errors"
	"net/http"

	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

// namesOtherPassword reports whether a repeated sign-up for an unconfirmed
// account gives a password other than the one it has. Call it outside a
// transaction, since comparing passwords is slow.
func (a *API) namesOtherPassword(ctx context.Context, db *storage.Connection, user *models.User, password string) (bool, error) {
	if user.HasConfirmedContact() || !user.HasPassword() {
		return false, nil
	}
	current := *user // Authenticate may set the password anew on its receiver
	same, _, err := current.Authenticate(ctx, db, password, a.config.Security.DBEncryption.DecryptionKeys, false, "")
	return !same, err
}

// isSentTooOften reports whether err refuses a mail or text for its frequency.
func isSentTooOften(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && (httpErr.ErrorCode == apierrors.ErrorCodeOverEmailSendRateLimit ||
		httpErr.ErrorCode == apierrors.ErrorCodeOverSMSSendRateLimit)
}

// A password set before anything on an account was confirmed lasts only if the
// sign-up that set it is confirmed, and no sign-up after it named another one:
// then the two may be different people. Every other way of reaching an unconfirmed
// account (a sign-in code or link, a recovery, an invite) calls this in the
// transaction it does its own work in, so that the two happen together.
func (a *API) discardPendingPassword(r *http.Request, conn *storage.Connection, userID uuid.UUID) error {
	return conn.Transaction(func(tx *storage.Connection) error {
		user, err := models.LockUserAgainstChange(tx, userID)
		if err != nil {
			return err
		}
		if user.HasConfirmedContact() || !user.HasPassword() {
			return nil
		}
		user.EncryptedPassword = nil
		if err := tx.UpdateOnly(user, "encrypted_password"); err != nil {
			return err
		}
		return models.NewAuditLogEntry(a.config.AuditLog, r, tx, user, models.UserModifiedAction, "", map[string]interface{}{
			"reason": "unconfirmed_password_cleared",
		})
	})
}
