package auth

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/fatih/structs"
	"github.com/gofrs/uuid"
	"github.com/pkg/errors"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/metering"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/provider"
	"github.com/supatype/server/internal/auth/sms_provider"
	"github.com/supatype/server/internal/auth/storage"
)

// reservedIdentityClaims are the identity_data keys an account is found and
// trusted by. Only the server sets them.
var reservedIdentityClaims = []string{"sub", "iss", "email", "email_verified", "phone", "phone_verified"}

// SignupParams are the parameters the Signup endpoint accepts
type SignupParams struct {
	Email               string                 `json:"email"`
	Phone               string                 `json:"phone"`
	Password            string                 `json:"password"`
	Data                map[string]interface{} `json:"data"`
	Provider            string                 `json:"-"`
	Aud                 string                 `json:"-"`
	Channel             string                 `json:"channel"`
	CodeChallengeMethod string                 `json:"code_challenge_method"`
	CodeChallenge       string                 `json:"code_challenge"`

	// emailSent and phoneSent record that the request body carried that key,
	// blank or not. A blank one is a signup whose form lost its email or phone,
	// which is what tells it apart from an anonymous sign-in.
	emailSent bool
	phoneSent bool
}

// UnmarshalJSON decodes the body as usual and also notes whether it named an
// email or a phone at all, which the plain string fields cannot show.
func (p *SignupParams) UnmarshalJSON(body []byte) error {
	type plain SignupParams
	aux := struct {
		*plain
		Email *string `json:"email"`
		Phone *string `json:"phone"`
	}{plain: (*plain)(p)}
	if err := json.Unmarshal(body, &aux); err != nil {
		return err
	}
	p.emailSent = takeSent(&p.Email, aux.Email)
	p.phoneSent = takeSent(&p.Phone, aux.Phone)
	return nil
}

// takeSent copies a decoded key into its field and reports whether the body
// carried the key at all.
func takeSent(field, sent *string) bool {
	if sent == nil {
		return false
	}
	*field = *sent
	return true
}

// isAnonymousSignIn reports whether the body asks for an anonymous account:
// no email key, no phone key and no password.
func (p *SignupParams) isAnonymousSignIn() bool {
	return !p.emailSent && !p.phoneSent && p.Email == "" && p.Phone == "" && p.Password == ""
}

// missingContactError names what a signup with neither an email nor a phone
// left out: the blank field it sent, or both when it sent neither.
func (p *SignupParams) missingContactError() error {
	switch {
	case p.emailSent:
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Email is required")
	case p.phoneSent:
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Phone is required")
	default:
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Signup requires an email or phone number")
	}
}

func (a *API) validateSignupParams(ctx context.Context, p *SignupParams) error {
	config := a.config

	// Checked before the password so that a missing email or phone is the error
	// a form gets, whatever it sent as the password.
	if p.Email == "" && p.Phone == "" {
		return p.missingContactError()
	}
	if p.Password == "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Signup requires a valid password")
	}
	if err := a.checkPasswordStrength(ctx, p.Password); err != nil {
		return err
	}
	if p.Email != "" && p.Phone != "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Only an email address or phone number should be provided on signup.")
	}
	if p.Provider == "phone" && !sms_provider.IsValidMessageChannel(p.Channel, config) {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, InvalidChannelError)
	}
	// PKCE not needed as phone signups already return access token in body
	if p.Phone != "" && p.CodeChallenge != "" {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "PKCE not supported for phone signups")
	}
	if err := validatePKCEParams(p.CodeChallengeMethod, p.CodeChallenge); err != nil {
		return err
	}

	return nil
}

func (p *SignupParams) ConfigureDefaults() {
	if p.Email != "" {
		p.Provider = "email"
	} else if p.Phone != "" {
		p.Provider = "phone"
	}
	if p.Data == nil {
		p.Data = make(map[string]interface{})
	}

	// For backwards compatibility, we default to SMS if params Channel is not specified
	if p.Phone != "" && p.Channel == "" {
		p.Channel = sms_provider.SMSProvider
	}
}

func (params *SignupParams) ToUserModel(isSSOUser bool) (user *models.User, err error) {
	switch params.Provider {
	case "email":
		user, err = models.NewUser("", params.Email, params.Password, params.Aud, params.Data)
	case "phone":
		user, err = models.NewUser(params.Phone, "", params.Password, params.Aud, params.Data)
	case "anonymous":
		user, err = models.NewUser("", "", "", params.Aud, params.Data)
		user.IsAnonymous = true
	default:
		// handles external provider case
		user, err = models.NewUser("", params.Email, params.Password, params.Aud, params.Data)
	}
	if err != nil {
		err = apierrors.NewInternalServerError("Database error creating user").WithInternalError(err)
		return
	}
	user.IsSSOUser = isSSOUser
	if user.AppMetaData == nil {
		user.AppMetaData = make(map[string]interface{})
	}

	user.Identities = make([]models.Identity, 0)

	if params.Provider != "anonymous" {
		// TODO: Deprecate "provider" field
		user.AppMetaData["provider"] = params.Provider

		user.AppMetaData["providers"] = []string{params.Provider}
	}

	return user, nil
}

// Signup is the endpoint for registering a new user
func (a *API) Signup(w http.ResponseWriter, r *http.Request) error {
	return a.signUp(w, r, false)
}

// autoconfirms reports whether a new account that signs up with provider is
// confirmed at once, with nothing sent.
func (a *API) autoconfirms(provider string) bool {
	return provider == "email" && a.config.Mailer.Autoconfirm ||
		provider == "phone" && a.config.Sms.Autoconfirm
}

// signUp registers a new user, or sends an unconfirmed one their confirmation
// again. forSignInCode is set when the request is for a sign-in code or link:
// the confirmation that is sent then is that code, and the account's pending
// password goes with the sending, so a refused request leaves it alone.
func (a *API) signUp(w http.ResponseWriter, r *http.Request, forSignInCode bool) error {
	ctx := r.Context()
	config := a.config
	db := a.db.WithContext(ctx)

	if config.DisableSignup {
		return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeSignupDisabled, "Signups not allowed for this instance")
	}

	params := &SignupParams{}
	if err := retrieveRequestParams(r, params); err != nil {
		return err
	}

	params.ConfigureDefaults()

	if err := a.validateSignupParams(ctx, params); err != nil {
		return err
	}

	var err error
	flowType := getFlowFromChallenge(params.CodeChallenge)

	var user *models.User
	var grantParams models.GrantParams

	grantParams.FillGrantParams(r)

	params.Aud = a.requestAud(ctx, r)

	switch params.Provider {
	case "email":
		if !config.External.Email.Enabled {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeEmailProviderDisabled, "Email signups are disabled")
		}
		params.Email, err = a.validateEmail(params.Email)
		if err != nil {
			return err
		}
		// A signup that has to send a confirmation is refused before the account is
		// looked up. With autoconfirm on nothing is sent, so nothing is refused.
		if !config.Mailer.Autoconfirm {
			if err := a.requireAuthorizedEmail(params.Email); err != nil {
				return err
			}
		}
		user, err = models.IsDuplicatedEmail(db, params.Email, params.Aud, nil, config.Experimental.ProvidersWithOwnLinkingDomain)
	case "phone":
		if !config.External.Phone.Enabled {
			return apierrors.NewBadRequestError(apierrors.ErrorCodePhoneProviderDisabled, "Phone signups are disabled")
		}
		params.Phone, err = validatePhone(params.Phone)
		if err != nil {
			return err
		}
		user, err = models.FindUserByPhoneAndAudience(db, params.Phone, params.Aud)
	default:
		msg := ""
		if config.External.Email.Enabled && config.External.Phone.Enabled {
			msg = "Sign up only available with email or phone provider"
		} else if config.External.Email.Enabled {
			msg = "Sign up only available with email provider"
		} else if config.External.Phone.Enabled {
			msg = "Sign up only available with phone provider"
		} else {
			msg = "Sign up with this provider not possible"
		}

		return apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "%s", msg)
	}

	if err != nil && !models.IsNotFoundError(err) {
		return apierrors.NewInternalServerError("Database error finding user").WithInternalError(err)
	}

	isExisting := user != nil
	autoconfirm := a.autoconfirms(params.Provider)
	dropPassword := forSignInCode
	if isExisting && !forSignInCode {
		if dropPassword, err = a.namesOtherPassword(ctx, db, user, params.Password); err != nil {
			return apierrors.NewInternalServerError("Error checking password").WithInternalError(err)
		}
	}

	var signupUser *models.User
	if !isExisting {
		// always call this outside of a database transaction as this method
		// can be computationally hard and block due to password hashing
		signupUser, err = params.ToUserModel(false /* <- isSSOUser */)
		if err != nil {
			return err
		}
		if err := a.triggerBeforeUserCreated(r, db, signupUser); err != nil {
			return err
		}
	}

	err = db.Transaction(func(tx *storage.Connection) error {
		var terr error
		if isExisting {
			// With either identifier confirmed the account is somebody's, and a
			// sign-up proves nothing about who is asking. Auto-confirm vouches for
			// new accounts only, so there the account has to confirm by a code.
			if user.HasConfirmedContact() || (autoconfirm && !forSignInCode) ||
				(params.Provider == "email" && a.isUsedUnconfirmed(user)) {
				return UserExistsError
			}
			// do not update the user because we can't be sure of their claimed identity
		} else {
			user, terr = a.signupNewUser(tx, signupUser)
			if terr != nil {
				return terr
			}
		}
		identity, terr := models.FindIdentityByIdAndProvider(tx, user.ID.String(), params.Provider)
		if terr != nil {
			if !models.IsNotFoundError(terr) {
				return terr
			}
			identityData := structs.Map(provider.Claims{
				Subject: user.ID.String(),
				Email:   user.GetEmail(),
			})
			userMetaData := addClientData(identityData, params.Data)
			identity, terr = a.createNewIdentity(tx, user, params.Provider, identityData)
			if terr != nil {
				return terr
			}
			if terr := user.RemoveUnconfirmedIdentities(tx, identity, userMetaData); terr != nil {
				return terr
			}
		}
		user.Identities = []models.Identity{*identity}

		if params.Provider == "email" && !user.IsConfirmed() {
			if autoconfirm && !isExisting {
				if terr = models.NewAuditLogEntry(config.AuditLog, r, tx, user, models.UserSignedUpAction, "", map[string]interface{}{
					"provider": params.Provider,
				}); terr != nil {
					return terr
				}
				if terr = user.Confirm(tx); terr != nil {
					return apierrors.NewInternalServerError("Database error updating user").WithInternalError(terr)
				}
			} else {
				if terr = models.NewAuditLogEntry(config.AuditLog, r, tx, user, models.UserConfirmationRequestedAction, "", map[string]interface{}{
					"provider": params.Provider,
				}); terr != nil {
					return terr
				}
				if isPKCEFlow(flowType) {
					_, terr := generateFlowState(tx, params.Provider, models.EmailSignup, params.CodeChallengeMethod, params.CodeChallenge, &user.ID)
					if terr != nil {
						return terr
					}
				}
				if terr = a.sendConfirmation(r, tx, user, flowType); terr != nil {
					return terr
				}
			}
		} else if params.Provider == "phone" && !user.IsPhoneConfirmed() {
			if autoconfirm && !isExisting {
				if terr = models.NewAuditLogEntry(config.AuditLog, r, tx, user, models.UserSignedUpAction, "", map[string]interface{}{
					"provider": params.Provider,
					"channel":  params.Channel,
				}); terr != nil {
					return terr
				}
				if terr = user.ConfirmPhone(tx); terr != nil {
					return apierrors.NewInternalServerError("Database error updating user").WithInternalError(terr)
				}
			} else {
				if terr = models.NewAuditLogEntry(config.AuditLog, r, tx, user, models.UserConfirmationRequestedAction, "", map[string]interface{}{
					"provider": params.Provider,
				}); terr != nil {
					return terr
				}
				if _, terr := a.sendPhoneConfirmation(r, tx, user, params.Phone, phoneConfirmationOtp, params.Channel); terr != nil {
					return terr
				}
			}
		}

		if isExisting && dropPassword {
			// After the sending, which can wait on a hook: the user row is not
			// locked meanwhile.
			if terr = a.discardPendingPassword(r, tx, user.ID); terr != nil {
				return apierrors.NewInternalServerError("Database error updating user").WithInternalError(terr)
			}
		}
		return nil
	})

	if err != nil {
		if errors.Is(err, UserExistsError) {
			err = db.Transaction(func(tx *storage.Connection) error {
				if terr := models.NewAuditLogEntry(config.AuditLog, r, tx, user, models.UserRepeatedSignUpAction, "", map[string]interface{}{
					"provider": params.Provider,
				}); terr != nil {
					return terr
				}
				return nil
			})
			if err != nil {
				return err
			}
			if config.Mailer.Autoconfirm || config.Sms.Autoconfirm {
				return apierrors.NewUnprocessableEntityError(apierrors.ErrorCodeUserAlreadyExists, "User already registered")
			}
			return sendJSON(w, http.StatusOK, a.repeatedSignupUser(params, nil))
		}
		if isExisting && dropPassword && !forSignInCode && isSentTooOften(err) {
			// The confirmation sent before still opens the account.
			if derr := a.discardPendingPassword(r, db, user.ID); derr != nil {
				return apierrors.NewInternalServerError("Database error updating user").WithInternalError(derr)
			}
		}
		return err
	}

	// handles case where Mailer.Autoconfirm is true or Phone.Autoconfirm is true
	if user.IsConfirmed() || user.IsPhoneConfirmed() {
		var token *AccessTokenResponse
		err = db.Transaction(func(tx *storage.Connection) error {
			var terr error
			if terr = models.NewAuditLogEntry(config.AuditLog, r, tx, user, models.LoginAction, "", map[string]interface{}{
				"provider": params.Provider,
			}); terr != nil {
				return terr
			}
			token, terr = a.issueRefreshToken(r, w.Header(), tx, user, models.PasswordGrant, grantParams)

			if terr != nil {
				return terr
			}
			return nil
		})
		if err != nil {
			return err
		}
		metering.RecordLogin(metering.LoginTypePassword, user.ID, &metering.LoginData{
			Provider: params.Provider,
			// add extra context to indicate this is immediate login right after signup
			Extra: map[string]interface{}{
				"immediate_login_after_signup": true,
			},
		})
		return sendJSON(w, http.StatusOK, token)
	}
	if user.HasBeenInvited() {
		// Remove sensitive fields
		user.UserMetaData = map[string]interface{}{}
		user.Identities = []models.Identity{}
	}

	// Trigger the after user created hook.
	if err := a.triggerAfterUserCreated(r, db, user); err != nil {
		return apierrors.NewInternalServerError("Error invoking hook").WithInternalError(err)
	}
	if isExisting {
		user = a.repeatedSignupUser(params, user)
	}
	return sendJSON(w, http.StatusOK, user)
}

// addClientData adds the client's data to identityData, leaving out the claims
// only the server sets, and returns the user_metadata, which keeps all of it.
func addClientData(identityData, data map[string]interface{}) map[string]interface{} {
	userMetaData := maps.Clone(identityData)
	for k, v := range data {
		if _, ok := identityData[k]; ok {
			continue
		}
		userMetaData[k] = v
		if !slices.Contains(reservedIdentityClaims, k) {
			identityData[k] = v
		}
	}
	return userMetaData
}

// repeatedSignupUser answers a sign-up for an account that exists, with the
// fields a first sign-up has. It is built from the request, so it carries
// nothing of that account.
//
// pending is the account when it was sent its confirmation again, and nil when
// nothing was sent. A pending one is answered with its own ID and identity,
// since that is the account the confirmation opens. Without one the identities
// are empty, which clients read as "this address already has an account".
func (a *API) repeatedSignupUser(params *SignupParams, pending *models.User) *models.User {
	now := time.Now()
	stored := now.Round(time.Microsecond) // as the database keeps it
	id := uuid.Must(uuid.NewV4())
	if pending != nil {
		id = pending.ID
	}
	identityData := structs.Map(provider.Claims{Subject: id.String(), Email: params.Email})
	u := &models.User{
		ID:                 id,
		Aud:                params.Aud,
		Role:               a.newUserRole(),
		CreatedAt:          stored,
		UpdatedAt:          stored,
		ConfirmationSentAt: &now,
		UserMetaData:       addClientData(identityData, params.Data),
		AppMetaData: map[string]interface{}{
			"provider":  params.Provider,
			"providers": []string{params.Provider},
		},
		Identities: make([]models.Identity, 0),
	}

	switch params.Provider {
	case "email":
		u.Email = storage.NullString(params.Email)
	case "phone":
		u.Phone = storage.NullString(params.Phone)
	}
	if pending != nil {
		u.Identities = identitiesAsNew(pending.Identities, u, identityData)
	}
	return u
}

// identitiesAsNew is identities as a first sign-up answered with u has them.
func identitiesAsNew(identities []models.Identity, u *models.User, identityData map[string]interface{}) []models.Identity {
	shown := make([]models.Identity, 0, len(identities))
	for _, identity := range identities {
		identity.IdentityData, identity.Email = identityData, u.Email
		identity.CreatedAt, identity.UpdatedAt, identity.LastSignInAt = u.CreatedAt, u.UpdatedAt, u.ConfirmationSentAt
		shown = append(shown, identity)
	}
	return shown
}

// newUserRole is the role a new account gets.
func (a *API) newUserRole() string {
	if role := strings.TrimSpace(a.config.JWT.DefaultGroupName); role != "" {
		return role
	}
	return "authenticated"
}

func (a *API) signupNewUser(conn *storage.Connection, user *models.User) (*models.User, error) {
	err := conn.Transaction(func(tx *storage.Connection) error {
		var terr error
		if terr = tx.Create(user); terr != nil {
			return apierrors.NewInternalServerError("Database error saving new user").WithInternalError(terr)
		}
		if terr = user.SetRole(tx, a.newUserRole()); terr != nil {
			return apierrors.NewInternalServerError("Database error updating user").WithInternalError(terr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// there may be triggers or generated column values in the database that will modify the
	// user data as it is being inserted. thus we load the user object
	// again to fetch those changes.
	if err := conn.Reload(user); err != nil {
		return nil, apierrors.NewInternalServerError("Database error loading user after sign-up").WithInternalError(err)
	}
	return user, nil
}
