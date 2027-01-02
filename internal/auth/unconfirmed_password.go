package auth

import (
	"net/http"

	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
)

// A password set before anything on an account was confirmed lasts only if the
// sign-up that set it is confirmed. Every other way of reaching an unconfirmed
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
