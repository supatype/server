package auth

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/gofrs/uuid"
	pkgerrors "github.com/pkg/errors"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/metering"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/utilities"
)

// PasskeyAuthenticationOptionsParams is the request body for POST /passkeys/authentication/options.
// An empty body (or no email) starts discoverable-credential sign-in. Passing an email starts
// email-first sign-in and limits the allow list to that account's passkeys.
type PasskeyAuthenticationOptionsParams struct {
	Email string `json:"email"`
}

// PasskeyAuthenticationOptionsResponse is the response body for POST /passkeys/authentication/options.
type PasskeyAuthenticationOptionsResponse struct {
	ChallengeID string                        `json:"challenge_id"`
	Options     *protocol.CredentialAssertion `json:"options"`
	ExpiresAt   int64                         `json:"expires_at"`
}

// PasskeyAuthenticationVerifyParams is the request body for POST /passkeys/authentication/verify.
type PasskeyAuthenticationVerifyParams struct {
	ChallengeID        string          `json:"challenge_id"`
	CredentialResponse json.RawMessage `json:"credential_response"`
}

// PasskeyAuthenticationOptions handles POST /passkeys/authentication/options.
// Unauthenticated. Generates WebAuthn assertion options for discoverable sign-in, or for the
// account named by email when an email is given.
func (a *API) PasskeyAuthenticationOptions(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	config := a.config
	db := a.db.WithContext(ctx)

	params := &PasskeyAuthenticationOptionsParams{}
	body, err := utilities.GetBodyBytes(r)
	if err != nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeBadJSON, "Could not read request body")
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, params); err != nil {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeBadJSON, "Could not parse request body as JSON: %v", err)
		}
	}

	webAuthn, err := a.getPasskeyWebAuthn()
	if err != nil {
		return apierrors.NewInternalServerError("Failed to initialize WebAuthn").WithInternalError(err)
	}

	options, session, challengeUserID, err := a.passkeyAssertionOptions(ctx, r, db, webAuthn, strings.TrimSpace(params.Email))
	if err != nil {
		return err
	}

	expiresAt := time.Now().Add(config.WebAuthn.ChallengeExpiryDuration)
	challenge := models.NewWebAuthnChallenge(
		challengeUserID,
		models.WebAuthnChallengeTypeAuthentication,
		&models.WebAuthnSessionData{SessionData: session},
		expiresAt,
	)
	if err := db.Create(challenge); err != nil {
		return apierrors.NewInternalServerError("Database error storing challenge").WithInternalError(err)
	}

	return sendJSON(w, http.StatusOK, &PasskeyAuthenticationOptionsResponse{
		ChallengeID: challenge.ID.String(),
		Options:     options,
		ExpiresAt:   expiresAt.Unix(),
	})
}

func (a *API) passkeyAssertionOptions(
	ctx context.Context,
	r *http.Request,
	db *storage.Connection,
	webAuthn *webauthn.WebAuthn,
	email string,
) (*protocol.CredentialAssertion, *webauthn.SessionData, *uuid.UUID, error) {
	if email == "" {
		options, session, err := webAuthn.BeginDiscoverableLogin()
		if err != nil {
			return nil, nil, nil, apierrors.NewInternalServerError("Failed to generate WebAuthn authentication options").WithInternalError(err)
		}
		return options, session, nil, nil
	}

	aud := a.requestAud(ctx, r)
	user, err := models.FindUserByEmailAndAudience(db, email, aud)
	if err != nil {
		if models.IsNotFoundError(err) {
			return nil, nil, nil, apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, InvalidLoginMessage)
		}
		return nil, nil, nil, apierrors.NewInternalServerError("Database error querying schema").WithInternalError(err)
	}
	creds, err := models.FindWebAuthnCredentialsByUserID(db, user.ID)
	if err != nil {
		return nil, nil, nil, apierrors.NewInternalServerError("Database error loading passkeys").WithInternalError(err)
	}
	if len(creds) == 0 {
		return nil, nil, nil, apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, InvalidLoginMessage)
	}
	options, session, err := webAuthn.BeginLogin(newWebAuthnUser(user, creds))
	if err != nil {
		return nil, nil, nil, apierrors.NewInternalServerError("Failed to generate WebAuthn authentication options").WithInternalError(err)
	}
	userID := user.ID
	return options, session, &userID, nil
}

// PasskeyAuthenticationVerify handles POST /passkeys/authentication/verify.
// Unauthenticated. Verifies the WebAuthn assertion, consumes its challenge, records the
// sign count and issues a session with the same rules as password sign-in. A passkey is a
// first factor: the session is AAL1 with a passkey AMR claim, and accounts with verified MFA
// factors still complete the MFA challenge for AAL2.
func (a *API) PasskeyAuthenticationVerify(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	db := a.db.WithContext(ctx)

	params, err := parsePasskeyAuthenticationVerifyParams(r)
	if err != nil {
		return err
	}
	challenge, err := loadPasskeyAuthenticationChallenge(db, params.ChallengeID)
	if err != nil {
		return err
	}
	parsedResponse, err := parseCredentialAssertionResponse(params.CredentialResponse)
	if err != nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnVerificationFailed, "Invalid credential response").WithInternalError(err)
	}
	webAuthn, err := a.getPasskeyWebAuthn()
	if err != nil {
		return apierrors.NewInternalServerError("Failed to initialize WebAuthn").WithInternalError(err)
	}
	user, storedCredential, assertionCredential, err := a.resolvePasskeyAssertion(db, challenge, parsedResponse, webAuthn)
	if err != nil {
		return err
	}
	if err := checkPasskeyAccountStatus(user); err != nil {
		return err
	}
	if assertionCredential.Authenticator.CloneWarning ||
		parsedResponse.Response.AuthenticatorData.Counter < storedCredential.SignCount {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnVerificationFailed, "Credential verification failed")
	}
	token, err := a.finishPasskeySignIn(r, w, db, user, challenge, storedCredential, assertionCredential)
	if err != nil {
		return err
	}
	metering.RecordLogin(metering.LoginTypePasskey, user.ID, &metering.LoginData{
		Provider: "passkey",
	})
	return sendJSON(w, http.StatusOK, token)
}

func parsePasskeyAuthenticationVerifyParams(r *http.Request) (*PasskeyAuthenticationVerifyParams, error) {
	params := &PasskeyAuthenticationVerifyParams{}
	body, err := utilities.GetBodyBytes(r)
	if err != nil {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeBadJSON, "Could not read request body")
	}
	if err := json.Unmarshal(body, params); err != nil {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeBadJSON, "Could not parse request body as JSON: %v", err)
	}
	if params.ChallengeID == "" {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "challenge_id is required")
	}
	if len(params.CredentialResponse) == 0 || string(bytes.TrimSpace(params.CredentialResponse)) == "null" {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "credential_response is required")
	}
	return params, nil
}

func loadPasskeyAuthenticationChallenge(db *storage.Connection, challengeIDValue string) (*models.WebAuthnChallenge, error) {
	challengeID, err := uuid.FromString(challengeIDValue)
	if err != nil {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "challenge_id must be a valid UUID")
	}
	challenge, err := models.FindWebAuthnChallengeByID(db, challengeID)
	if err != nil {
		if models.IsNotFoundError(err) {
			return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnChallengeNotFound, "Challenge not found")
		}
		return nil, apierrors.NewInternalServerError("Database error loading challenge").WithInternalError(err)
	}
	if challenge.IsExpired() {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnChallengeExpired, "Challenge has expired")
	}
	if challenge.ChallengeType != models.WebAuthnChallengeTypeAuthentication {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeValidationFailed, "Invalid challenge type")
	}
	if challenge.SessionData == nil || challenge.SessionData.SessionData == nil {
		return nil, apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnChallengeNotFound, "Challenge not found")
	}
	return challenge, nil
}

// finishPasskeySignIn consumes the challenge, updates the credential, audits the login and issues
// the session in one transaction, with the challenge row locked so a replay cannot race it.
func (a *API) finishPasskeySignIn(
	r *http.Request,
	w http.ResponseWriter,
	db *storage.Connection,
	user *models.User,
	challenge *models.WebAuthnChallenge,
	storedCredential *models.WebAuthnCredential,
	assertionCredential *webauthn.Credential,
) (*AccessTokenResponse, error) {
	config := a.config
	var grantParams models.GrantParams
	grantParams.FillGrantParams(r)

	var token *AccessTokenResponse
	err := db.Transaction(func(tx *storage.Connection) error {
		var locked models.WebAuthnChallenge
		if terr := tx.RawQuery("SELECT * FROM "+models.WebAuthnChallenge{}.TableName()+" WHERE id = ? FOR UPDATE", challenge.ID).First(&locked); terr != nil {
			if pkgerrors.Cause(terr) == sql.ErrNoRows {
				return apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnChallengeNotFound, "Challenge not found")
			}
			return terr
		}
		if terr := locked.Delete(tx); terr != nil {
			return terr
		}
		if terr := storedCredential.UpdateSignCount(tx, assertionCredential.Authenticator.SignCount); terr != nil {
			return terr
		}
		if terr := storedCredential.UpdateLastUsedAt(tx); terr != nil {
			return terr
		}
		if terr := models.NewAuditLogEntry(config.AuditLog, r, tx, user, models.LoginAction, "", map[string]interface{}{
			"provider":   "passkey",
			"passkey_id": storedCredential.ID,
		}); terr != nil {
			return terr
		}
		issued, terr := a.tokenService.IssueRefreshToken(r, w.Header(), tx, user, models.PasskeyLogin, grantParams)
		if terr != nil {
			return terr
		}
		token = issued
		return nil
	})
	if err != nil {
		if httpErr, ok := err.(*apierrors.HTTPError); ok {
			return nil, httpErr
		}
		return nil, apierrors.NewInternalServerError("Database error signing in with passkey").WithInternalError(err)
	}
	return token, nil
}

// resolvePasskeyAssertion validates the assertion against the challenge's stored session data.
// An email-first challenge knows its user; a discoverable challenge resolves the user from the
// credential ID in the assertion.
func (a *API) resolvePasskeyAssertion(
	db *storage.Connection,
	challenge *models.WebAuthnChallenge,
	parsedResponse *protocol.ParsedCredentialAssertionData,
	webAuthn *webauthn.WebAuthn,
) (*models.User, *models.WebAuthnCredential, *webauthn.Credential, error) {
	sessionData := *challenge.SessionData.SessionData
	if challenge.UserID != nil {
		return resolveEmailFirstPasskeyAssertion(db, *challenge.UserID, sessionData, parsedResponse, webAuthn)
	}
	return resolveDiscoverablePasskeyAssertion(db, sessionData, parsedResponse, webAuthn)
}

func resolveEmailFirstPasskeyAssertion(
	db *storage.Connection,
	userID uuid.UUID,
	sessionData webauthn.SessionData,
	parsedResponse *protocol.ParsedCredentialAssertionData,
	webAuthn *webauthn.WebAuthn,
) (*models.User, *models.WebAuthnCredential, *webauthn.Credential, error) {
	user, err := models.FindUserByID(db, userID)
	if err != nil {
		if models.IsNotFoundError(err) {
			return nil, nil, nil, apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, InvalidLoginMessage)
		}
		return nil, nil, nil, apierrors.NewInternalServerError("Database error loading user").WithInternalError(err)
	}
	creds, err := models.FindWebAuthnCredentialsByUserID(db, user.ID)
	if err != nil {
		return nil, nil, nil, apierrors.NewInternalServerError("Database error loading passkeys").WithInternalError(err)
	}
	assertionCredential, err := webAuthn.ValidateLogin(newWebAuthnUser(user, creds), sessionData, parsedResponse)
	if err != nil {
		return nil, nil, nil, apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnVerificationFailed, "Credential verification failed").WithInternalError(err)
	}
	storedCredential := findPasskeyCredential(creds, assertionCredential.ID)
	if storedCredential == nil {
		return nil, nil, nil, apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnCredentialNotFound, "Passkey not found")
	}
	return user, storedCredential, assertionCredential, nil
}

func resolveDiscoverablePasskeyAssertion(
	db *storage.Connection,
	sessionData webauthn.SessionData,
	parsedResponse *protocol.ParsedCredentialAssertionData,
	webAuthn *webauthn.WebAuthn,
) (*models.User, *models.WebAuthnCredential, *webauthn.Credential, error) {
	storedCredential, err := models.FindWebAuthnCredentialByCredentialID(db, parsedResponse.RawID)
	if err != nil {
		if models.IsNotFoundError(err) {
			return nil, nil, nil, apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnCredentialNotFound, "Passkey not found")
		}
		return nil, nil, nil, apierrors.NewInternalServerError("Database error loading passkey").WithInternalError(err)
	}
	user, err := models.FindUserByID(db, storedCredential.UserID)
	if err != nil {
		if models.IsNotFoundError(err) {
			return nil, nil, nil, apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnCredentialNotFound, "Passkey not found")
		}
		return nil, nil, nil, apierrors.NewInternalServerError("Database error loading user").WithInternalError(err)
	}
	creds, err := models.FindWebAuthnCredentialsByUserID(db, user.ID)
	if err != nil {
		return nil, nil, nil, apierrors.NewInternalServerError("Database error loading passkeys").WithInternalError(err)
	}
	webAuthnUser := newWebAuthnUser(user, creds)
	_, assertionCredential, err := webAuthn.ValidatePasskeyLogin(
		func(rawID, userHandle []byte) (webauthn.User, error) {
			return webAuthnUser, nil
		},
		sessionData,
		parsedResponse,
	)
	if err != nil {
		return nil, nil, nil, apierrors.NewBadRequestError(apierrors.ErrorCodeWebAuthnVerificationFailed, "Credential verification failed").WithInternalError(err)
	}
	return user, storedCredential, assertionCredential, nil
}

func findPasskeyCredential(creds []*models.WebAuthnCredential, credentialID []byte) *models.WebAuthnCredential {
	for _, cred := range creds {
		if bytes.Equal(cred.CredentialID, credentialID) {
			return cred
		}
	}
	return nil
}

func checkPasskeyAccountStatus(user *models.User) error {
	if user.DeletedAt != nil {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeInvalidCredentials, InvalidLoginMessage)
	}
	if user.IsBanned() {
		return apierrors.NewBadRequestError(apierrors.ErrorCodeUserBanned, "User is banned")
	}
	if user.GetEmail() != "" {
		if !user.IsConfirmed() {
			return apierrors.NewBadRequestError(apierrors.ErrorCodeEmailNotConfirmed, "Email not confirmed")
		}
		return nil
	}
	if user.GetPhone() != "" && !user.IsPhoneConfirmed() {
		return apierrors.NewBadRequestError(apierrors.ErrorCodePhoneNotConfirmed, "Phone not confirmed")
	}
	return nil
}

// parseCredentialAssertionResponse parses a WebAuthn assertion response from raw JSON.
func parseCredentialAssertionResponse(raw json.RawMessage) (*protocol.ParsedCredentialAssertionData, error) {
	var car protocol.CredentialAssertionResponse
	if err := json.Unmarshal(raw, &car); err != nil {
		return nil, err
	}
	return car.Parse()
}
