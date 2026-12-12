package auth

import (
	"context"
	"errors"
	"net/http"
	"reflect"

	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/grants"
	"github.com/supatype/server/internal/auth/metering"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/provider"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/auth/trustedtoken"
	"github.com/supatype/server/internal/observability"
)

// TokenExchangeProviderPrefix starts the provider name of every identity a token exchange creates.
// The entry's name follows it, so an identity from one entry is never the same identity as one
// from another entry, from a password, or from an OAuth provider.
const TokenExchangeProviderPrefix = "token_exchange:"

// isTokenExchangeGrant reports whether a grant_type names the token exchange grant, by either name.
// The names live in the grants package so the sign-in tally uses the same list.
func isTokenExchangeGrant(grant string) bool {
	return grants.IsTokenExchange(grant)
}

// TokenExchangeGrantParams are the parameters the TokenExchangeGrant method accepts. The tenant
// and subject are not parameters: they come only from the checked token.
type TokenExchangeGrantParams struct {
	SubjectToken string `json:"subject_token"`
}

// TokenExchangeGrant swaps a token from a trusted outside issuer for a session.
func (a *API) TokenExchangeGrant(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	config := a.config
	if len(config.TrustedTokenIssuers) == 0 {
		return apierrors.NewOAuthError("unsupported_grant_type", "token exchange is not enabled")
	}

	params := &TokenExchangeGrantParams{}
	if err := retrieveRequestParams(r, params); err != nil {
		return err
	}
	if params.SubjectToken == "" {
		return apierrors.NewOAuthError("invalid_request", "subject_token required")
	}

	res, err := a.trustedTokens.Verify(ctx, params.SubjectToken)
	if err != nil {
		return a.refuseExchange(r, err)
	}
	// The key is fetched before the user is signed in, so the session lookup below can use it. A
	// failure is logged inside and never stops the sign-in.
	keyReady := a.obtainKey(ctx, r, res, params.SubjectToken)
	return a.completeExchange(ctx, w, r, res, keyReady)
}

// refuseExchange answers every refusal alike, so a caller learns nothing about which check failed.
// The reason goes to the log; the token never does.
func (a *API) refuseExchange(r *http.Request, err error) error {
	log := observability.GetLogEntry(r).Entry
	var refusal *trustedtoken.Refusal
	if errors.As(err, &refusal) {
		log = log.WithField("reason", string(refusal.Reason)).WithField("integration", refusal.Integration)
	}
	log.Info("Token exchange refused")
	return apierrors.NewOAuthError("invalid_grant", "Invalid subject token").WithInternalError(err)
}

func (a *API) completeExchange(ctx context.Context, w http.ResponseWriter, r *http.Request, res *trustedtoken.Result, keyReady bool) error {
	db := a.db.WithContext(ctx)
	providerType := TokenExchangeProviderPrefix + res.Integration
	userData := exchangeIdentity(res)
	if err := a.triggerBeforeUserCreatedExternal(r, db, &userData, providerType); err != nil {
		return err
	}

	user, token, created, err := a.signInExchange(db, w, r, &userData, providerType, res, keyReady)
	if err != nil {
		return a.exchangeError(r, err)
	}
	if created {
		if err := a.triggerAfterUserCreated(r, db, user); err != nil {
			return err
		}
	}

	metering.RecordLogin(metering.LoginTypeTokenExchange, token.User.ID, &metering.LoginData{Provider: providerType})
	return sendJSON(w, http.StatusOK, token)
}

// exchangeIdentity is the identity the token proves. It carries no email, so nothing links it to a
// user who signed up another way.
func exchangeIdentity(res *trustedtoken.Result) provider.UserProvidedData {
	return provider.UserProvidedData{
		Metadata: &provider.Claims{
			Subject:      res.Subject,
			CustomClaims: map[string]interface{}{"integration": res.Integration},
		},
		Emails: []provider.Email{},
	}
}

// signInExchange finds or creates the user and issues the session in one transaction.
func (a *API) signInExchange(db *storage.Connection, w http.ResponseWriter, r *http.Request, userData *provider.UserProvidedData, providerType string, res *trustedtoken.Result, keyReady bool) (*models.User, *AccessTokenResponse, bool, error) {
	var grantParams models.GrantParams
	grantParams.FillGrantParams(r)
	// The end is stored as the session's not_after, which refreshing never moves, so the session ends
	// this long after creation. A global session time box is checked separately on every refresh, so
	// the shorter of the two wins.
	sessionEnd := a.Now().Add(res.SessionLifetime)
	grantParams.SessionNotAfter = &sessionEnd

	var user *models.User
	var token *AccessTokenResponse
	var created bool
	err := db.Transaction(func(tx *storage.Connection) error {
		var terr error
		user, created, terr = a.exchangeUser(tx, r, userData, providerType, res, keyReady)
		if terr != nil {
			return terr
		}
		token, terr = a.issueRefreshToken(r, w.Header(), tx, user, models.TokenExchange, grantParams)
		return terr
	})
	return user, token, created, err
}

// exchangeUser finds or creates the user for the identity and writes the token's claims to it. No
// email is offered, so the account is never linked to an existing email, password or OAuth user.
func (a *API) exchangeUser(tx *storage.Connection, r *http.Request, userData *provider.UserProvidedData, providerType string, res *trustedtoken.Result, keyReady bool) (*models.User, bool, error) {
	decision, user, err := a.createAccountFromExternalIdentity(tx, r, userData, providerType, true)
	if err != nil {
		return nil, false, err
	}
	if err := checkStoredTenant(user, res); err != nil {
		return nil, false, err
	}
	if err := applyExchangeMetadata(tx, user, res); err != nil {
		return nil, false, err
	}
	if err := a.applySessionValues(tx, r, user, res, keyReady); err != nil {
		return nil, false, err
	}
	return user, decision == models.CreateAccount, nil
}

// applySessionValues copies the values the integration's session lookup finds into the user's
// app_metadata, before the session token is issued so they are in it. A lookup that fails copies
// nothing and the sign-in goes on. Values the user already holds are not looked up again.
func (a *API) applySessionValues(tx *storage.Connection, r *http.Request, user *models.User, res *trustedtoken.Result, keyReady bool) error {
	if !keyReady {
		return nil
	}
	values := a.sessionValues(r.Context(), r, res, user.AppMetaData)
	if len(values) == 0 {
		return nil
	}
	return user.UpdateAppMetaData(tx, values)
}

// checkStoredTenant refuses an exchange whose token names a tenant other than the one stored on
// the user the identity resolves to. The identity key already holds the tenant, so this is a second
// line of defence: it stops an exchange from moving a user between tenants whatever else goes
// wrong. A user with no tenant key yet takes the token's. A tenant key that is present must be the
// token's tenant as a string: a value of any other type is not "no tenant", it is a mismatch, so
// it is never overwritten.
func checkStoredTenant(user *models.User, res *trustedtoken.Result) error {
	if res.Tenant == "" {
		return nil
	}
	raw, present := user.AppMetaData["tenant"]
	if !present {
		return nil
	}
	if stored, ok := raw.(string); !ok || stored != res.Tenant {
		return &trustedtoken.Refusal{
			Reason:      trustedtoken.ReasonTenantMoved,
			Integration: res.Integration,
			Err:         errors.New("the user's stored tenant differs from the token's tenant"),
		}
	}
	return nil
}

// applyExchangeMetadata writes the token's claims to the user, and writes nothing for a map whose
// values the user already holds.
func applyExchangeMetadata(tx *storage.Connection, user *models.User, res *trustedtoken.Result) error {
	if !metadataHolds(user.AppMetaData, res.AppMetadata) {
		if err := user.UpdateAppMetaData(tx, res.AppMetadata); err != nil {
			return err
		}
	}
	if !metadataHolds(user.UserMetaData, res.UserMetadata) {
		return user.UpdateUserMetaData(tx, res.UserMetadata)
	}
	return nil
}

// metadataHolds reports whether every key in updates is already in stored with an equal value.
// Values are compared exactly (reflect.DeepEqual), so a number the database returned in another
// Go type than the token's counts as different and is written again: a write is never skipped when
// the values differ.
func metadataHolds(stored, updates map[string]any) bool {
	for key, value := range updates {
		current, ok := stored[key]
		if !ok || !reflect.DeepEqual(current, value) {
			return false
		}
	}
	return true
}

// exchangeError answers an error from the sign-in transaction. A refusal (the stored tenant
// differs) is answered and logged like any other, and the rest is the shared transaction answer.
func (a *API) exchangeError(r *http.Request, err error) error {
	var refusal *trustedtoken.Refusal
	if errors.As(err, &refusal) {
		return a.refuseExchange(r, err)
	}
	return transactionError(err)
}
