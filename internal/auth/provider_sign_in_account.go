package auth

import (
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/fatih/structs"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/provider"
	"github.com/supatype/server/internal/auth/storage"
)

// namesUnconfirmedEmail reports whether an unconfirmed account got its email
// from a provider. A wallet and a trusted token carry no email, so an address
// next to one of those came from an administrator.
func namesUnconfirmedEmail(user *models.User) bool {
	return !user.HasConfirmedContact() && slices.ContainsFunc(user.Identities, func(identity models.Identity) bool {
		switch identity.Provider {
		case "email", "phone", "web3":
			return false
		}
		return !strings.HasPrefix(identity.Provider, TokenExchangeProviderPrefix)
	})
}

// isUsedUnconfirmed reports whether the account is in use through its provider
// although the email is not confirmed, which AllowUnverifiedEmailSignIns allows.
// A sign-up treats it as it treats a confirmed account, and leaves it alone.
func (a *API) isUsedUnconfirmed(user *models.User) bool {
	return a.config.Mailer.AllowUnverifiedEmailSignIns && namesUnconfirmedEmail(user)
}

// keepOnlyEmail is for a person who proves they hold the email of an account
// that a provider or an anonymous session made without verifying that email.
// They may not be who used it before, so the account keeps its email and nothing
// that was set up before: the provider, the password, the sessions, the second
// factors and passkeys all go.
func (a *API) keepOnlyEmail(r *http.Request, tx *storage.Connection, user *models.User) error {
	if !namesUnconfirmedEmail(user) && (user.HasConfirmedContact() || !user.IsAnonymous) {
		return nil
	}
	if err := a.discardPendingPassword(r, tx, user.ID); err != nil {
		return err
	}
	user.EncryptedPassword, user.IsAnonymous = nil, false
	if err := tx.UpdateOnly(user, "is_anonymous"); err != nil {
		return err
	}
	identity, err := models.FindIdentityByIdAndProvider(tx, user.ID.String(), "email")
	if models.IsNotFoundError(err) {
		identity, err = a.createNewIdentity(tx, user, "email", structs.Map(provider.Claims{
			Subject: user.ID.String(),
			Email:   user.GetEmail(),
		}))
	}
	if err != nil {
		return err
	}
	if err := user.RemoveUnconfirmedIdentities(tx, identity, maps.Clone(identity.IdentityData)); err != nil {
		return err
	}
	user.Identities = []models.Identity{*identity}
	if err := user.ClearPendingTokens(tx); err != nil {
		return err
	}
	if err := removeSignInMethods(tx, user); err != nil {
		return err
	}
	return models.NewAuditLogEntry(a.config.AuditLog, r, tx, user, models.UserModifiedAction, "", map[string]interface{}{
		"reason": "unverified_provider_removed",
	})
}

// removeSignInMethods ends the user's sessions and removes their second factors
// and passkeys.
func removeSignInMethods(tx *storage.Connection, user *models.User) error {
	if err := models.Logout(tx, user.ID); err != nil {
		return err
	}
	if err := models.DeleteFactorsByUserId(tx, user.ID); err != nil {
		return err
	}
	user.Factors = nil
	return models.DeleteWebAuthnCredentialsByUserID(tx, user.ID)
}
