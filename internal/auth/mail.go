package auth

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/supatype/server/internal/auth/hooks/v0hooks"
	mail "github.com/supatype/server/internal/auth/mailer"
	"github.com/supatype/server/internal/auth/mailer/validateclient"
	"github.com/supatype/server/internal/observability"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/badoux/checkmail"
	"github.com/fatih/structs"
	"github.com/pkg/errors"
	"github.com/sethvargo/go-password/password"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/crypto"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/provider"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/utilities"
)

var (
	EmailRateLimitExceeded error = errors.New("email rate limit exceeded")
	emailSendCounter             = observability.ObtainMetricCounter("global_auth_email_send_operations_total", "Number of email send operations")
	emailErrorsCounter           = observability.ObtainMetricCounter("global_auth_email_send_errors_total", "Number of email send errors")
)

type GenerateLinkParams struct {
	Type       string                 `json:"type"`
	Email      string                 `json:"email"`
	NewEmail   string                 `json:"new_email"`
	Password   string                 `json:"password"`
	Data       map[string]interface{} `json:"data"`
	RedirectTo string                 `json:"redirect_to"`
}

type GenerateLinkResponse struct {
	models.User
	ActionLink       string `json:"action_link"`
	EmailOtp         string `json:"email_otp"`
	HashedToken      string `json:"hashed_token"`
	VerificationType string `json:"verification_type"`
	RedirectTo       string `json:"redirect_to"`
}

func (a *API) adminGenerateLink(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	db := a.db.WithContext(ctx)
	config := a.config
	mailer := a.Mailer()
	adminUser := getAdminUser(ctx)
	params := &GenerateLinkParams{}
	if err := retrieveRequestParams(r, params); err != nil {
		return err
	}

	var err error
	params.Email, err = a.validateEmail(params.Email)
	if err != nil {
		return err
	}
	referrer := utilities.GetReferrer(r, config)
	if utilities.IsRedirectURLValid(config, params.RedirectTo) {
		referrer = params.RedirectTo
	}

	aud := a.requestAud(ctx, r)
	user, err := models.FindUserByEmailAndAudience(db, params.Email, aud)
	if err != nil {
		if models.IsNotFoundError(err) {
			switch params.Type {
			case mail.MagicLinkVerification:
				params.Type = mail.SignupVerification
				params.Password, err = password.Generate(64, 10, 1, false, true)
				if err != nil {
					// password generation must always succeed
					panic(err)
				}
			case mail.RecoveryVerification, mail.EmailChangeCurrentVerification, mail.EmailChangeNewVerification:
				return apierrors.NewNotFoundError(apierrors.ErrorCodeUserNotFound, "User with this email not found")
			}
		} else {
			return apierrors.NewInternalServerError("Database error finding user").WithInternalError(err)
		}
	}

	var url string
	now := time.Now()
	otp := crypto.GenerateOtp(config.Mailer.OtpLength)

	hashedToken := crypto.GenerateTokenHash(params.Email, otp)

	var (
		createdUser bool
		signupUser  *models.User
		inviteUser  *models.User
	)
	switch {
	case params.Type == mail.SignupVerification && user == nil:
		signupParams := &SignupParams{
			Email:    params.Email,
			Password: params.Password,
			Data:     params.Data,
			Provider: "email",
			Aud:      aud,
		}

		if err := a.validateSignupParams(ctx, signupParams); err != nil {
			return err
		}

		signupUser, err = signupParams.ToUserModel(false /* <- isSSOUser */)
		if err != nil {
			return err
		}
		if err := a.triggerBeforeUserCreated(r, db, signupUser); err != nil {
			return err
		}

	case params.Type == mail.InviteVerification && user == nil:
		signupParams := &SignupParams{
			Email:    params.Email,
			Data:     params.Data,
			Provider: "email",
			Aud:      aud,
		}

		inviteUser, err = signupParams.ToUserModel(false /* <- isSSOUser */)
		if err != nil {
			return err
		}
		if err := a.triggerBeforeUserCreated(r, db, inviteUser); err != nil {
			return err
		}
	}

	err = db.Transaction(func(tx *storage.Connection) error {
		var terr error
		switch params.Type {
		case mail.MagicLinkVerification, mail.RecoveryVerification:
			if terr = models.NewAuditLogEntry(config.AuditLog, r, tx, user, models.UserRecoveryRequestedAction, "", nil); terr != nil {
				return terr
			}
			user.RecoveryToken = hashedToken
			user.RecoverySentAt = &now
			terr = tx.UpdateOnly(user, "recovery_token", "recovery_sent_at")
			if terr != nil {
				terr = errors.Wrap(terr, "Database error updating user for recovery")
				return terr
			}

			terr = models.CreateOneTimeToken(tx, user.ID, user.GetEmail(), user.RecoveryToken, models.RecoveryToken)
			if terr != nil {
				terr = errors.Wrap(terr, "Database error creating recovery token in admin")
				return terr
			}
		case mail.InviteVerification:
			if user != nil {
				if user.IsConfirmed() {
					return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailExists, DuplicateEmailMsg)
				}
			} else {
				createdUser = true
				user, terr = a.signupNewUser(tx, inviteUser)
				if terr != nil {
					return terr
				}
				identity, terr := a.createNewIdentity(tx, user, "email", structs.Map(provider.Claims{
					Subject: user.ID.String(),
					Email:   user.GetEmail(),
				}))
				if terr != nil {
					return terr
				}
				user.Identities = []models.Identity{*identity}
			}
			if terr = models.NewAuditLogEntry(config.AuditLog, r, tx, adminUser, models.UserInvitedAction, "", map[string]interface{}{
				"user_id":    user.ID,
				"user_email": user.Email,
			}); terr != nil {
				return terr
			}
			user.ConfirmationToken = hashedToken
			user.ConfirmationSentAt = &now
			user.InvitedAt = &now
			terr = tx.UpdateOnly(user, "confirmation_token", "confirmation_sent_at", "invited_at")
			if terr != nil {
				terr = errors.Wrap(terr, "Database error updating user for invite")
				return terr
			}
			terr = models.CreateOneTimeToken(tx, user.ID, user.GetEmail(), user.ConfirmationToken, models.ConfirmationToken)
			if terr != nil {
				terr = errors.Wrap(terr, "Database error creating confirmation token for invite in admin")
				return terr
			}
		case mail.SignupVerification:
			if user != nil {
				if user.IsConfirmed() {
					return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailExists, DuplicateEmailMsg)
				}
				if err := user.UpdateUserMetaData(tx, params.Data); err != nil {
					return apierrors.NewInternalServerError("Database error updating user").WithInternalError(err)
				}
			} else {
				// you should never use SignupParams with
				// password here to generate a new user, use
				// signupUser which is a model generated from
				// SignupParams above
				createdUser = true
				user, terr = a.signupNewUser(tx, signupUser)
				if terr != nil {
					return terr
				}
				identity, terr := a.createNewIdentity(tx, user, "email", structs.Map(provider.Claims{
					Subject: user.ID.String(),
					Email:   user.GetEmail(),
				}))
				if terr != nil {
					return terr
				}
				user.Identities = []models.Identity{*identity}
			}
			user.ConfirmationToken = hashedToken
			user.ConfirmationSentAt = &now
			terr = tx.UpdateOnly(user, "confirmation_token", "confirmation_sent_at")
			if terr != nil {
				terr = errors.Wrap(terr, "Database error updating user for confirmation")
				return terr
			}
			terr = models.CreateOneTimeToken(tx, user.ID, user.GetEmail(), user.ConfirmationToken, models.ConfirmationToken)
			if terr != nil {
				terr = errors.Wrap(terr, "Database error creating confirmation token for signup in admin")
				return terr
			}
		case mail.EmailChangeCurrentVerification, mail.EmailChangeNewVerification:
			if !config.Mailer.SecureEmailChangeEnabled && params.Type == "email_change_current" {
				return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Enable secure email change to generate link for current email")
			}
			params.NewEmail, terr = a.validateEmail(params.NewEmail)
			if terr != nil {
				return terr
			}
			if duplicateUser, terr := models.IsDuplicatedEmail(tx, params.NewEmail, user.Aud, user, config.Experimental.ProvidersWithOwnLinkingDomain); terr != nil {
				return apierrors.NewInternalServerError("Database error checking email").WithInternalError(terr)
			} else if duplicateUser != nil {
				return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailExists, DuplicateEmailMsg)
			}
			now := time.Now()
			user.EmailChangeSentAt = &now
			user.EmailChange = params.NewEmail
			user.EmailChangeConfirmStatus = zeroConfirmation
			if params.Type == "email_change_current" {
				user.EmailChangeTokenCurrent = hashedToken
			} else if params.Type == "email_change_new" {
				user.EmailChangeTokenNew = crypto.GenerateTokenHash(params.NewEmail, otp)
			}
			terr = tx.UpdateOnly(user, "email_change_token_current", "email_change_token_new", "email_change", "email_change_sent_at", "email_change_confirm_status")
			if terr != nil {
				terr = errors.Wrap(terr, "Database error updating user for email change")
				return terr
			}
			if user.EmailChangeTokenCurrent != "" {
				terr = models.CreateOneTimeToken(tx, user.ID, user.GetEmail(), user.EmailChangeTokenCurrent, models.EmailChangeTokenCurrent)
				if terr != nil {
					terr = errors.Wrap(terr, "Database error creating email change token current in admin")
					return terr
				}
			}
			if user.EmailChangeTokenNew != "" {
				terr = models.CreateOneTimeToken(tx, user.ID, user.EmailChange, user.EmailChangeTokenNew, models.EmailChangeTokenNew)
				if terr != nil {
					terr = errors.Wrap(terr, "Database error creating email change token new in admin")
					return terr
				}
			}
		default:
			return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Invalid email action link type requested: %v", params.Type)
		}

		if terr != nil {
			return terr
		}

		externalURL := getExternalHost(ctx)
		url, terr = mailer.GetEmailActionLink(user, params.Type, referrer, externalURL)
		if terr != nil {
			return terr
		}
		return nil
	})
	if err != nil {
		return err
	}

	if createdUser {
		if err := a.triggerAfterUserCreated(r, db, user); err != nil {
			return err
		}
	}

	resp := GenerateLinkResponse{
		User:             *user,
		ActionLink:       url,
		EmailOtp:         otp,
		HashedToken:      hashedToken,
		VerificationType: params.Type,
		RedirectTo:       referrer,
	}
	return sendJSON(w, http.StatusOK, resp)
}

func (a *API) sendConfirmation(r *http.Request, tx *storage.Connection, u *models.User, flowType models.FlowType) error {
	var err error

	config := a.config
	maxFrequency := config.SMTP.MaxFrequency
	otpLength := config.Mailer.OtpLength

	if err = validateSentWithinFrequencyLimit(u.ConfirmationSentAt, maxFrequency); err != nil {
		return err
	}
	oldToken := u.ConfirmationToken
	otp := crypto.GenerateOtp(otpLength)

	token := crypto.GenerateTokenHash(u.GetEmail(), otp)
	u.ConfirmationToken = addFlowPrefixToToken(token, flowType)
	now := time.Now()
	if err = a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType:     mail.SignupVerification,
		otp:                 otp,
		tokenHashWithPrefix: u.ConfirmationToken,
	}); err != nil {
		u.ConfirmationToken = oldToken
		return sendEmailError(err, "Error sending confirmation email")
	}
	u.ConfirmationSentAt = &now
	if err := tx.UpdateOnly(u, "confirmation_token", "confirmation_sent_at"); err != nil {
		return apierrors.NewInternalServerError("Error sending confirmation email").WithInternalError(errors.Wrap(err, "Database error updating user for confirmation"))
	}

	if err := models.CreateOneTimeToken(tx, u.ID, u.GetEmail(), u.ConfirmationToken, models.ConfirmationToken); err != nil {
		return apierrors.NewInternalServerError("Error sending confirmation email").WithInternalError(errors.Wrap(err, "Database error creating confirmation token"))
	}

	return nil
}

func (a *API) sendInvite(r *http.Request, tx *storage.Connection, u *models.User) error {
	config := a.config
	otpLength := config.Mailer.OtpLength
	var err error
	oldToken := u.ConfirmationToken
	otp := crypto.GenerateOtp(otpLength)

	u.ConfirmationToken = crypto.GenerateTokenHash(u.GetEmail(), otp)
	now := time.Now()
	err = a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType:     mail.InviteVerification,
		otp:                 otp,
		tokenHashWithPrefix: u.ConfirmationToken,
	})
	if err != nil {
		u.ConfirmationToken = oldToken
		return sendEmailError(err, "Error sending invite email")
	}
	u.InvitedAt = &now
	u.ConfirmationSentAt = &now
	err = tx.UpdateOnly(u, "confirmation_token", "confirmation_sent_at", "invited_at")
	if err != nil {
		return apierrors.NewInternalServerError("Error inviting user").WithInternalError(errors.Wrap(err, "Database error updating user for invite"))
	}

	err = models.CreateOneTimeToken(tx, u.ID, u.GetEmail(), u.ConfirmationToken, models.ConfirmationToken)
	if err != nil {
		return apierrors.NewInternalServerError("Error inviting user").WithInternalError(errors.Wrap(err, "Database error creating confirmation token for invite"))
	}

	return nil
}

func (a *API) sendPasswordRecovery(r *http.Request, tx *storage.Connection, u *models.User, flowType models.FlowType) error {
	config := a.config
	otpLength := config.Mailer.OtpLength

	if err := validateSentWithinFrequencyLimit(u.RecoverySentAt, config.SMTP.MaxFrequency); err != nil {
		return err
	}

	oldToken := u.RecoveryToken
	otp := crypto.GenerateOtp(otpLength)

	token := crypto.GenerateTokenHash(u.GetEmail(), otp)
	u.RecoveryToken = addFlowPrefixToToken(token, flowType)
	now := time.Now()
	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType:     mail.RecoveryVerification,
		otp:                 otp,
		tokenHashWithPrefix: u.RecoveryToken,
	})
	if err != nil {
		u.RecoveryToken = oldToken
		return sendEmailError(err, "Error sending recovery email")
	}
	u.RecoverySentAt = &now

	if err := tx.UpdateOnly(u, "recovery_token", "recovery_sent_at"); err != nil {
		return apierrors.NewInternalServerError("Error sending recovery email").WithInternalError(errors.Wrap(err, "Database error updating user for recovery"))
	}

	if err := models.CreateOneTimeToken(tx, u.ID, u.GetEmail(), u.RecoveryToken, models.RecoveryToken); err != nil {
		return apierrors.NewInternalServerError("Error sending recovery email").WithInternalError(errors.Wrap(err, "Database error creating recovery token"))
	}

	return nil
}

func (a *API) sendReauthenticationOtp(r *http.Request, tx *storage.Connection, u *models.User) error {
	config := a.config
	maxFrequency := config.SMTP.MaxFrequency
	otpLength := config.Mailer.OtpLength

	if err := validateSentWithinFrequencyLimit(u.ReauthenticationSentAt, maxFrequency); err != nil {
		return err
	}

	oldToken := u.ReauthenticationToken
	otp := crypto.GenerateOtp(otpLength)

	u.ReauthenticationToken = crypto.GenerateTokenHash(u.GetEmail(), otp)
	now := time.Now()

	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType:     mail.ReauthenticationVerification,
		otp:                 otp,
		tokenHashWithPrefix: u.ReauthenticationToken,
	})
	if err != nil {
		u.ReauthenticationToken = oldToken
		return sendEmailError(err, "Error sending reauthentication email")
	}
	u.ReauthenticationSentAt = &now
	if err := tx.UpdateOnly(u, "reauthentication_token", "reauthentication_sent_at"); err != nil {
		return apierrors.NewInternalServerError("Error sending reauthentication email").WithInternalError(errors.Wrap(err, "Database error updating user for reauthentication"))
	}

	if err := models.CreateOneTimeToken(tx, u.ID, u.GetEmail(), u.ReauthenticationToken, models.ReauthenticationToken); err != nil {
		return apierrors.NewInternalServerError("Error sending reauthentication email").WithInternalError(errors.Wrap(err, "Database error creating reauthentication token"))
	}

	return nil
}

func (a *API) sendMagicLink(r *http.Request, tx *storage.Connection, u *models.User, flowType models.FlowType) error {
	var err error
	config := a.config
	otpLength := config.Mailer.OtpLength

	// since Magic Link is just a recovery with a different template and behaviour
	// around new users we will reuse the recovery db timer to prevent potential abuse
	if err := validateSentWithinFrequencyLimit(u.RecoverySentAt, config.SMTP.MaxFrequency); err != nil {
		return err
	}

	oldToken := u.RecoveryToken
	otp := crypto.GenerateOtp(otpLength)

	token := crypto.GenerateTokenHash(u.GetEmail(), otp)
	u.RecoveryToken = addFlowPrefixToToken(token, flowType)

	now := time.Now()
	if err = a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType:     mail.MagicLinkVerification,
		otp:                 otp,
		tokenHashWithPrefix: u.RecoveryToken,
	}); err != nil {
		u.RecoveryToken = oldToken
		return sendEmailError(err, "Error sending magic link email")
	}
	u.RecoverySentAt = &now
	if err := tx.UpdateOnly(u, "recovery_token", "recovery_sent_at"); err != nil {
		return apierrors.NewInternalServerError("Error sending magic link email").WithInternalError(errors.Wrap(err, "Database error updating user for recovery"))
	}

	if err := models.CreateOneTimeToken(tx, u.ID, u.GetEmail(), u.RecoveryToken, models.RecoveryToken); err != nil {
		return apierrors.NewInternalServerError("Error sending magic link email").WithInternalError(errors.Wrap(err, "Database error creating recovery token"))
	}

	return nil
}

// sendEmailChange sends out an email change token to the new email.
func (a *API) sendEmailChange(r *http.Request, tx *storage.Connection, u *models.User, email string, flowType models.FlowType) error {
	config := a.config
	otpLength := config.Mailer.OtpLength

	if err := validateSentWithinFrequencyLimit(u.EmailChangeSentAt, config.SMTP.MaxFrequency); err != nil {
		return err
	}

	otpNew := crypto.GenerateOtp(otpLength)

	u.EmailChange = email
	token := crypto.GenerateTokenHash(u.EmailChange, otpNew)
	u.EmailChangeTokenNew = addFlowPrefixToToken(token, flowType)

	otpCurrent := ""
	if config.Mailer.SecureEmailChangeEnabled && u.GetEmail() != "" {
		otpCurrent = crypto.GenerateOtp(otpLength)

		currentToken := crypto.GenerateTokenHash(u.GetEmail(), otpCurrent)
		u.EmailChangeTokenCurrent = addFlowPrefixToToken(currentToken, flowType)
	}

	u.EmailChangeConfirmStatus = zeroConfirmation
	now := time.Now()

	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType:     mail.EmailChangeVerification,
		otp:                 otpCurrent,
		otpNew:              otpNew,
		tokenHashWithPrefix: u.EmailChangeTokenNew,
	})
	if err != nil {
		return sendEmailError(err, "Error sending email change email")
	}

	u.EmailChangeSentAt = &now
	if err := tx.UpdateOnly(
		u,
		"email_change_token_current",
		"email_change_token_new",
		"email_change",
		"email_change_sent_at",
		"email_change_confirm_status",
	); err != nil {
		return apierrors.NewInternalServerError("Error sending email change email").WithInternalError(errors.Wrap(err, "Database error updating user for email change"))
	}

	if u.EmailChangeTokenCurrent != "" {
		if err := models.CreateOneTimeToken(tx, u.ID, u.GetEmail(), u.EmailChangeTokenCurrent, models.EmailChangeTokenCurrent); err != nil {
			return apierrors.NewInternalServerError("Error sending email change email").WithInternalError(errors.Wrap(err, "Database error creating email change token current"))
		}
	}

	if u.EmailChangeTokenNew != "" {
		if err := models.CreateOneTimeToken(tx, u.ID, u.EmailChange, u.EmailChangeTokenNew, models.EmailChangeTokenNew); err != nil {
			return apierrors.NewInternalServerError("Error sending email change email").WithInternalError(errors.Wrap(err, "Database error creating email change token new"))
		}
	}

	return nil
}

// sendEmailError is what a function that sends an email returns for the error
// sendEmail gave it: nil when the email went out, a 429 when the email rate
// limit was hit, an HTTPError as it is, a 422 when the provider permanently refused the address, and
// otherwise a 500 with message.
func sendEmailError(err error, message string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, EmailRateLimitExceeded) {
		return apierrors.NewTooManyRequestsError(apierrors.ErrorCodeOverEmailSendRateLimit, "%s", EmailRateLimitExceeded.Error())
	} else if herr, ok := err.(*HTTPError); ok {
		return herr
	}
	if refusedRecipient(err) {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeEmailAddressNotDeliverable,
			"The email address was refused by the email provider. Check the address and try again.").WithInternalError(err)
	}
	return apierrors.NewInternalServerError("%s", message).WithInternalError(err)
}

func (a *API) sendPasswordChangedNotification(r *http.Request, tx *storage.Connection, u *models.User) error {
	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType: mail.PasswordChangedNotification,
	})
	return sendEmailError(err, "Error sending password changed notification email")
}

func (a *API) sendEmailChangedNotification(r *http.Request, tx *storage.Connection, u *models.User, oldEmail string) error {
	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType: mail.EmailChangedNotification,
		oldEmail:        oldEmail,
	})
	return sendEmailError(err, "Error sending email changed notification email")
}

func (a *API) sendPhoneChangedNotification(r *http.Request, tx *storage.Connection, u *models.User, oldPhone string) error {
	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType: mail.PhoneChangedNotification,
		oldPhone:        oldPhone,
	})
	return sendEmailError(err, "Error sending phone changed notification email")
}

func (a *API) sendIdentityLinkedNotification(r *http.Request, tx *storage.Connection, u *models.User, provider string) error {
	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType: mail.IdentityLinkedNotification,
		provider:        provider,
	})
	return sendEmailError(err, "Error sending identity linked notification email")
}

// sendSSOLinkedNotification tells u that SSO is now how the account signs in.
// provider is a name a person recognises, not the sso:<id> provider type.
func (a *API) sendSSOLinkedNotification(r *http.Request, tx *storage.Connection, u *models.User, provider string) error {
	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType: mail.SSOLinkedNotification,
		provider:        provider,
	})
	return sendEmailError(err, "Error sending SSO linked notification email")
}

func (a *API) sendIdentityUnlinkedNotification(r *http.Request, tx *storage.Connection, u *models.User, provider string) error {
	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType: mail.IdentityUnlinkedNotification,
		provider:        provider,
	})
	return sendEmailError(err, "Error sending identity unlinked notification email")
}

func (a *API) sendMFAFactorEnrolledNotification(r *http.Request, tx *storage.Connection, u *models.User, factorType string) error {
	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType: mail.MFAFactorEnrolledNotification,
		factorType:      factorType,
	})
	return sendEmailError(err, "Error sending MFA factor enrolled notification email")
}

func (a *API) sendMFAFactorUnenrolledNotification(r *http.Request, tx *storage.Connection, u *models.User, factorType string) error {
	err := a.sendEmail(r, tx, u, sendEmailParams{
		emailActionType: mail.MFAFactorUnenrolledNotification,
		factorType:      factorType,
	})
	return sendEmailError(err, "Error sending MFA factor unenrolled notification email")
}

func (a *API) validateEmail(email string) (string, error) {
	if email == "" {
		return "", apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "An email address is required")
	}
	if len(email) > 255 {
		return "", apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "An email address is too long")
	}
	if err := checkmail.ValidateFormat(email); err != nil {
		return "", apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Unable to validate email address: %s", err.Error())
	}

	return strings.ToLower(email), nil
}

func validateSentWithinFrequencyLimit(sentAt *time.Time, frequency time.Duration) error {
	if sentAt != nil && sentAt.Add(frequency).After(time.Now()) {
		return apierrors.NewTooManyRequestsError(apierrors.ErrorCodeOverEmailSendRateLimit, "%s", generateFrequencyLimitErrorMessage(sentAt, frequency))
	}
	return nil
}

var emailLabelPattern = regexp.MustCompile("[+][^@]+@")

func (a *API) checkEmailAddressAuthorization(email string) bool {
	if len(a.config.External.Email.AuthorizedAddresses) > 0 {
		// allow labelled emails when authorization rules are in place
		normalized := emailLabelPattern.ReplaceAllString(email, "@")

		for _, authorizedAddress := range a.config.External.Email.AuthorizedAddresses {
			if strings.EqualFold(normalized, authorizedAddress) {
				return true
			}
		}

		return false
	}

	return true
}

type sendEmailParams struct {
	emailActionType     string
	otp                 string
	otpNew              string
	tokenHashWithPrefix string
	oldEmail            string
	oldPhone            string
	provider            string
	factorType          string
}

func (a *API) sendEmail(r *http.Request, tx *storage.Connection, u *models.User, params sendEmailParams) error {
	ctx := r.Context()
	config := a.config
	referrerURL := utilities.GetReferrer(r, config)
	externalURL := getExternalHost(ctx)
	otp := params.otp

	if params.emailActionType != mail.EmailChangeVerification {
		if u.GetEmail() != "" && !a.checkEmailAddressAuthorization(u.GetEmail()) {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeEmailAddressNotAuthorized, "Email address %q cannot be used as it is not authorized", u.GetEmail())
		}
	} else {
		// first check that the user can update their address to the
		// new one in u.EmailChange
		if u.EmailChange != "" && !a.checkEmailAddressAuthorization(u.EmailChange) {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeEmailAddressNotAuthorized, "Email address %q cannot be used as it is not authorized", u.EmailChange)
		}

		// if secure email change is enabled, check that the user
		// account (which could have been created before the authorized
		// address authorization restriction was enabled) can even
		// receive the confirmation message to the existing address
		if config.Mailer.SecureEmailChangeEnabled && u.GetEmail() != "" && !a.checkEmailAddressAuthorization(u.GetEmail()) {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeEmailAddressNotAuthorized, "Email address %q cannot be used as it is not authorized", u.GetEmail())
		}
	}

	// if the number of events is set to zero, we immediately apply rate limits.
	if config.RateLimitEmailSent.Events == 0 {
		emailRateLimitCounter.Add(
			ctx,
			1,
			metric.WithAttributeSet(attribute.NewSet(attribute.String("path", r.URL.Path))),
		)
		return EmailRateLimitExceeded
	}

	// Every send counts, whether or not the project asks for confirmations: a
	// project with them off still sends invitations, recovery, magic links,
	// one-time codes and email changes through the same sender, so skipping the
	// cap there left those uncapped.
	if ok := a.limiterOpts.Email.Allow(); !ok {
		emailRateLimitCounter.Add(
			ctx,
			1,
			metric.WithAttributeSet(attribute.NewSet(attribute.String("path", r.URL.Path))),
		)
		return EmailRateLimitExceeded
	}

	if config.Hook.SendEmail.Enabled {
		// When secure email change is disabled, we place the token for the new email on emailData.Token
		if params.emailActionType == mail.EmailChangeVerification && !config.Mailer.SecureEmailChangeEnabled && u.GetEmail() != "" {

			// BUG(cstockton): This introduced a bug which mismatched the token
			// and hash fields, such that:
			//
			// 	EmailData.TokenHashNew = Hash(CurEmail, EmailData.Token)
			// 	EmailData.TokenHash    = Hash(NewEmail, EmailData.TokenNew)
			//
			// Specifically with email changes we should look to fix this
			// behavior in a BC way to maintain that:
			//
			//   Token      Always contains the Token for user.email
			//   TokenHash  Always contains the Hash for user.email
			//
			//   Token      Always contains the Token for user.email_new
			//   TokenHash  Always contains the Hash for user.email_new
			//
			otp = params.otpNew
		}

		emailData := mail.EmailData{
			Token:           otp,
			EmailActionType: params.emailActionType,
			RedirectTo:      referrerURL,
			SiteURL:         externalURL.String(),
			TokenHash:       params.tokenHashWithPrefix,
		}
		if params.emailActionType == mail.EmailChangeVerification {
			if config.Mailer.SecureEmailChangeEnabled && u.GetEmail() != "" {
				emailData.TokenNew = params.otpNew
				emailData.TokenHashNew = u.EmailChangeTokenCurrent
			} else if emailData.Token == "" && u.EmailChange != "" {

				// BUG(cstockton): This matches the current behavior but is not
				// intuitive and should be changed in a future release. See the
				// comment above for more details.
				emailData.Token = params.otpNew
			}
		}

		// Augment the email data for the email send hook with notification-specific fields
		switch params.emailActionType {
		case mail.EmailChangedNotification:
			emailData.OldEmail = params.oldEmail
		case mail.PhoneChangedNotification:
			emailData.OldPhone = params.oldPhone
		case mail.IdentityLinkedNotification, mail.IdentityUnlinkedNotification, mail.SSOLinkedNotification:
			emailData.Provider = params.provider
		case mail.MFAFactorEnrolledNotification, mail.MFAFactorUnenrolledNotification:
			emailData.FactorType = params.factorType
		}

		input := v0hooks.NewSendEmailInput(
			r,
			u,
			emailData,
		)
		output := v0hooks.SendEmailOutput{}
		return a.hooksMgr.InvokeHook(tx, r, input, &output)
	}

	return a.deliverTemplatedEmailSwitch(ctx, r, u, referrerURL, externalURL, otp, params)
}

// deliverTemplatedEmailSwitch renders and sends a templated email (no send-email HTTP hook).
func (a *API) deliverTemplatedEmailSwitch(
	ctx context.Context,
	r *http.Request,
	u *models.User,
	referrerURL string,
	externalURL *url.URL,
	otp string,
	params sendEmailParams,
) error {
	if externalURL == nil {
		return apierrors.NewInternalServerError("missing external URL for email delivery")
	}

	// Increment email send operations here, since this metric is meant to count number of mail
	// send operations rather than simply number of attempts to send mail
	emailSendCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("type", params.emailActionType)))

	mr := a.Mailer()
	var err error
	switch params.emailActionType {
	case mail.SignupVerification:
		err = mr.ConfirmationMail(r, u, otp, referrerURL, externalURL)
	case mail.MagicLinkVerification:
		err = mr.MagicLinkMail(r, u, otp, referrerURL, externalURL)
	case mail.ReauthenticationVerification:
		err = mr.ReauthenticateMail(r, u, otp)
	case mail.RecoveryVerification:
		err = mr.RecoveryMail(r, u, otp, referrerURL, externalURL)
	case mail.InviteVerification:
		err = mr.InviteMail(r, u, otp, referrerURL, externalURL)
	case mail.EmailChangeVerification:
		err = mr.EmailChangeMail(r, u, params.otpNew, otp, referrerURL, externalURL)
	case mail.PasswordChangedNotification:
		err = mr.PasswordChangedNotificationMail(r, u)
	case mail.EmailChangedNotification:
		err = mr.EmailChangedNotificationMail(r, u, params.oldEmail)
	case mail.PhoneChangedNotification:
		err = mr.PhoneChangedNotificationMail(r, u, params.oldPhone)
	case mail.IdentityLinkedNotification:
		err = mr.IdentityLinkedNotificationMail(r, u, params.provider)
	case mail.IdentityUnlinkedNotification:
		err = mr.IdentityUnlinkedNotificationMail(r, u, params.provider)
	case mail.MFAFactorEnrolledNotification:
		err = mr.MFAFactorEnrolledNotificationMail(r, u, params.factorType)
	case mail.MFAFactorUnenrolledNotification:
		err = mr.MFAFactorUnenrolledNotificationMail(r, u, params.factorType)
	case mail.SSOLinkedNotification:
		err = mr.SSOLinkedNotificationMail(r, u, params.provider)
	default:
		err = errors.New("invalid email action type")
	}

	switch {
	case errors.Is(err, validateclient.ErrInvalidEmailAddress),
		errors.Is(err, validateclient.ErrInvalidEmailFormat),
		errors.Is(err, validateclient.ErrInvalidEmailDNS):

		emailErrorsCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("type", params.emailActionType)))
		return apierrors.NewBadRequestError(
			apierrors.ErrorCodeEmailAddressInvalid,
			"Email address %q is invalid",
			u.GetEmail())
	case err != nil:
		emailErrorsCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("type", params.emailActionType)))
		return err
	default:
		return err
	}
}

// DeliverInboundSendEmailHook performs templated delivery for a verified send-email hook payload
// (same templates as the non-hook path). Caller must validate the Standard Webhooks signature first.
func (a *API) DeliverInboundSendEmailHook(r *http.Request, in *v0hooks.SendEmailInput) error {
	if in == nil || in.User == nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", "missing user in hook payload")
	}
	ed := in.EmailData
	if strings.TrimSpace(ed.SiteURL) == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", "missing email_data.site_url")
	}
	ext, err := url.Parse(ed.SiteURL)
	if err != nil || ext.Scheme == "" || ext.Host == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", "invalid email_data.site_url")
	}

	ctx := withExternalHost(r.Context(), ext)
	r2 := r.WithContext(ctx)
	externalURL := getExternalHost(ctx)
	if externalURL == nil {
		return apierrors.NewInternalServerError("missing external URL for email delivery")
	}

	otpNew := ed.TokenNew
	otpCur := ed.Token
	if ed.EmailActionType == mail.EmailChangeVerification && ed.TokenNew == "" {
		// Insecure email-change path only carries a single OTP on the wire (see sendEmail hook branch).
		otpNew = ed.Token
		otpCur = ed.Token
	}

	params := sendEmailParams{
		emailActionType: ed.EmailActionType,
		otp:             otpCur,
		otpNew:          otpNew,
		oldEmail:        ed.OldEmail,
		oldPhone:        ed.OldPhone,
		provider:        ed.Provider,
		factorType:      ed.FactorType,
	}

	return a.deliverTemplatedEmailSwitch(ctx, r2, in.User, ed.RedirectTo, externalURL, otpCur, params)
}
