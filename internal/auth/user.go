package auth

import (
	"context"
	"net/http"
	"time"

	"github.com/gofrs/uuid"
	"github.com/sirupsen/logrus"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/mailer"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/sms_provider"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/utilities"
)

// UserUpdateParams parameters for updating a user
type UserUpdateParams struct {
	Email               string                 `json:"email"`
	Password            *string                `json:"password"`
	CurrentPassword     *string                `json:"current_password,omitempty"`
	Nonce               string                 `json:"nonce"`
	Data                map[string]interface{} `json:"data"`
	AppData             map[string]interface{} `json:"app_metadata,omitempty"`
	Phone               string                 `json:"phone"`
	Channel             string                 `json:"channel"`
	CodeChallenge       string                 `json:"code_challenge"`
	CodeChallengeMethod string                 `json:"code_challenge_method"`
}

func (a *API) validateUserUpdateParams(ctx context.Context, p *UserUpdateParams) error {
	config := a.config

	if err := checkCodeChallengeMethod(p.CodeChallengeMethod); err != nil {
		return err
	}

	var err error
	if p.Email != "" {
		p.Email, err = a.validateEmail(p.Email)
		if err != nil {
			return err
		}
	}

	if p.Phone != "" {
		if p.Phone, err = validatePhone(p.Phone); err != nil {
			return err
		}
		if p.Channel == "" {
			p.Channel = sms_provider.SMSProvider
		}
		if !sms_provider.IsValidMessageChannel(p.Channel, config) {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, InvalidChannelError)
		}
	}

	if p.Password != nil {
		if err := a.checkPasswordStrength(ctx, *p.Password); err != nil {
			return err
		}
	}

	return nil
}

// UserGet returns a user
func (a *API) UserGet(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	claims := getClaims(ctx)
	if claims == nil {
		return apierrors.NewInternalServerError("Could not read claims")
	}

	aud := a.requestAud(ctx, r)
	audienceFromClaims, _ := claims.GetAudience()
	if len(audienceFromClaims) == 0 || aud != audienceFromClaims[0] {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Token audience doesn't match request audience")
	}

	user := getUser(ctx)
	return sendJSON(w, http.StatusOK, user)
}

// checkUserUpdateRules refuses a change that this account, or this sign-in to it, may not make.
func (a *API) checkUserUpdateRules(user *models.User, session *models.Session, params *UserUpdateParams) error {
	if params.AppData != nil && !isAdmin(user, a.config) {
		return apierrors.NewForbiddenError(apierrors.ErrorCodeNotAdmin, "Updating app_metadata requires admin privileges")
	}

	newPassword := params.Password != nil && *params.Password != ""
	newSignIn := newPassword ||
		(params.Email != "" && user.GetEmail() != params.Email) ||
		(params.Phone != "" && user.GetPhone() != params.Phone)

	if newSignIn && user.HasMFAEnabled() && (session == nil || !session.IsAAL2()) {
		return apierrors.NewHTTPError(http.StatusUnauthorized, apierrors.ErrorCodeInsufficientAAL, "AAL2 session is required to update email or password when MFA is enabled.")
	}

	if user.IsAnonymous && newPassword && params.Email == "" && params.Phone == "" {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeValidationFailed, "Updating password of an anonymous user without an email or phone is not allowed")
	}

	// TODO: Check if a user is SSO via rows in identities table, not via this flag.
	if user.IsSSOUser && (newSignIn || params.Nonce != "") {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeUserSSOManaged, "Updating email, phone, password of a SSO account only possible via SSO")
	}
	return nil
}

// needsReauthentication reports whether a new password needs a reauthentication code: the project asks
// for one unless the user signed in to this session recently.
func (a *API) needsReauthentication(session *models.Session) bool {
	return a.config.Security.UpdatePasswordRequireReauthentication &&
		(session == nil || time.Now().After(session.CreatedAt.Add(24*time.Hour)))
}

// checkNewPassword compares a new password, and the current one where the project asks for it, with
// the password user has.
func (a *API) checkNewPassword(ctx context.Context, conn *storage.Connection, user *models.User, session *models.Session, params *UserUpdateParams) error {
	if *params.Password == "" || !user.HasPassword() {
		return nil
	}
	matches := func(password string) (bool, error) {
		valid, _, err := user.Authenticate(ctx, conn, password, a.config.Security.DBEncryption.DecryptionKeys, false, "")
		return valid, err
	}

	// user may be in a password reset flow, where they do not have a currentPassword
	if a.config.Security.UpdatePasswordRequireCurrentPassword && (session == nil || !session.IsRecovery()) {
		if params.CurrentPassword == nil || *params.CurrentPassword == "" {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeCurrentPasswordRequired, "Current password required when setting new password.")
		}
		if valid, err := matches(*params.CurrentPassword); err != nil {
			return err
		} else if !valid {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeCurrentPasswordMismatch, "Current password required when setting new password.")
		}
	}

	if same, err := matches(*params.Password); err != nil {
		return err
	} else if same {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeSamePassword, "New password should be different from the old password.")
	}
	return nil
}

// holdUserForUpdate locks the user for the rest of the transaction and checks again, on the user and
// the session as they are now, what was checked before it began. The slow checks of a password and a
// code are repeated only when what they were compared with has changed.
func (a *API) holdUserForUpdate(ctx context.Context, tx *storage.Connection, checked *models.User, session *models.Session, params *UserUpdateParams) (*models.User, error) {
	if params.Password != nil {
		if err := models.LockFlowStatesInProgress(tx, checked.ID); err != nil {
			return nil, apierrors.NewInternalServerError("Database error locking flow states").WithInternalError(err)
		}
	}
	lock := models.LockUserAgainstChange
	if params.Phone != "" && a.config.Sms.Autoconfirm {
		lock = models.LockUser // the phone number changes in this transaction
	}
	gone := apierrors.NewForbiddenError(apierrors.ErrorCodeUserNotFound, "User from sub claim in JWT does not exist")
	user, err := holdActiveUser(tx, checked.ID, lock, gone)
	if err != nil {
		return nil, err
	}
	if session, err = readSessionAgain(tx, session); err != nil {
		return nil, err
	}
	if err := a.checkUserUpdateRules(user, session, params); err != nil {
		return nil, err
	}
	if params.Password == nil {
		return user, nil
	}
	if a.needsReauthentication(session) && user.ReauthenticationToken != checked.ReauthenticationToken {
		return nil, apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeReauthenticationNotValid, InvalidNonceMessage)
	}
	if utilities.StringValue(user.EncryptedPassword) != utilities.StringValue(checked.EncryptedPassword) {
		return user, a.checkNewPassword(ctx, tx, user, session, params)
	}
	return user, nil
}

// UserUpdate updates fields on a user
func (a *API) UserUpdate(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	db := a.db.WithContext(ctx)
	config := a.config
	aud := a.requestAud(ctx, r)

	params := &UserUpdateParams{}
	if err := retrieveRequestParams(r, params); err != nil {
		return err
	}

	user := getUser(ctx)
	session := getSession(ctx)

	if err := a.validateUserUpdateParams(ctx, params); err != nil {
		return err
	}

	if err := a.checkUserUpdateRules(user, session, params); err != nil {
		return err
	}

	if params.Email != "" && user.GetEmail() != params.Email {
		if duplicateUser, err := models.IsDuplicatedEmail(db, params.Email, aud, user, config.Experimental.ProvidersWithOwnLinkingDomain); err != nil {
			return apierrors.NewInternalServerError("Database error checking email").WithInternalError(err)
		} else if duplicateUser != nil {
			return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailExists, DuplicateEmailMsg)
		}
	}

	if params.Phone != "" && user.GetPhone() != params.Phone {
		if exists, err := models.IsDuplicatedPhone(db, params.Phone, aud); err != nil {
			return apierrors.NewInternalServerError("Database error checking phone").WithInternalError(err)
		} else if exists {
			return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodePhoneExists, DuplicatePhoneMsg)
		}
	}

	checked := *user
	if params.Password != nil {
		if a.needsReauthentication(session) {
			if len(params.Nonce) == 0 {
				return apierrors.NewBadRequestError(apierrors.ErrorCodeReauthenticationNeeded, "Password update requires reauthentication")
			}
			if err := a.verifyReauthentication(params.Nonce, config, user); err != nil {
				return err
			}
		}
		if err := a.checkNewPassword(ctx, db, user, session, params); err != nil {
			return err
		}
		if err := user.SetPassword(ctx, *params.Password, config.Security.DBEncryption.Encrypt, config.Security.DBEncryption.EncryptionKeyID, config.Security.DBEncryption.EncryptionKey); err != nil {
			return err
		}
	}
	newPassword := user.EncryptedPassword

	err := db.Transaction(func(tx *storage.Connection) error {
		var terr error
		if user, terr = a.holdUserForUpdate(ctx, tx, &checked, session, params); terr != nil {
			return terr
		}
		if params.Password != nil {
			user.EncryptedPassword = newPassword
			var sessionID *uuid.UUID
			if session != nil {
				sessionID = &session.ID
			}

			if terr = user.UpdatePassword(tx, sessionID); terr != nil {
				return apierrors.NewInternalServerError("Error during password storage").WithInternalError(terr)
			}

			if terr := models.NewAuditLogEntry(config.AuditLog, r, tx, user, models.UserUpdatePasswordAction, "", nil); terr != nil {
				return terr
			}

			// send a Password Changed email notification to the user to inform them that their password has been changed
			if config.Mailer.Notifications.PasswordChangedEnabled && user.GetEmail() != "" {
				if err := a.sendPasswordChangedNotification(r, tx, user); err != nil {
					// we don't want to fail the whole request if the email can't be sent
					logrus.WithError(err).Warn("Unable to send password changed notification email")
				}
			}
		}

		if params.Data != nil {
			if terr = user.UpdateUserMetaData(tx, params.Data); terr != nil {
				return apierrors.NewInternalServerError("Error updating user").WithInternalError(terr)
			}
		}

		if params.AppData != nil {
			if terr = user.UpdateAppMetaData(tx, params.AppData); terr != nil {
				return apierrors.NewInternalServerError("Error updating user").WithInternalError(terr)
			}
		}

		if params.Email != "" && params.Email != user.GetEmail() {
			if user.IsAnonymous && config.Mailer.Autoconfirm {
				// anonymous users can add an email with automatic confirmation, which is similar to signing up
				// permanent users always need to verify their email address when changing it
				user.EmailChange = params.Email
				if _, terr := a.emailChangeVerify(r, tx, &VerifyParams{
					Type:  mailer.EmailChangeVerification,
					Email: params.Email,
				}, user); terr != nil {
					return terr
				}

			} else {
				flowType := getFlowFromChallenge(params.CodeChallenge)
				if isPKCEFlow(flowType) {
					_, terr := generateFlowState(tx, models.EmailChange.String(), models.EmailChange, params.CodeChallengeMethod, params.CodeChallenge, &user.ID)
					if terr != nil {
						return terr
					}

				}
				if terr = a.sendEmailChange(r, tx, user, params.Email, flowType); terr != nil {
					return terr
				}
			}
		}

		if params.Phone != "" && params.Phone != user.GetPhone() {
			if config.Sms.Autoconfirm {
				user.PhoneChange = params.Phone
				if _, terr := a.smsVerify(r, tx, user, &VerifyParams{
					Type:  phoneChangeVerification,
					Phone: params.Phone,
				}); terr != nil {
					return terr
				}
			} else {
				if _, terr := a.sendPhoneConfirmation(r, tx, user, params.Phone, phoneChangeVerification, params.Channel); terr != nil {
					return terr
				}
			}
		}

		if terr = models.NewAuditLogEntry(config.AuditLog, r, tx, user, models.UserModifiedAction, "", nil); terr != nil {
			return apierrors.NewInternalServerError("Error recording audit log entry").WithInternalError(terr)
		}

		return nil
	})
	if err != nil {
		return err
	}

	return sendJSON(w, http.StatusOK, user)
}
