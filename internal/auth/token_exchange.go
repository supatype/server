package auth

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/supatype/server/internal/auth/apierrors"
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

// tokenExchangeGrantType is the RFC 8693 name of the grant, also accepted.
const tokenExchangeGrantType = "urn:ietf:params:oauth:grant-type:token-exchange"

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

	res, err := a.trustedTokens.Verify(ctx, config.TrustedTokenIssuers, params.SubjectToken)
	if err != nil {
		return a.refuseExchange(r, err)
	}
	return a.completeExchange(ctx, w, r, res)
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

func (a *API) completeExchange(ctx context.Context, w http.ResponseWriter, r *http.Request, res *trustedtoken.Result) error {
	db := a.db.WithContext(ctx)
	providerType := TokenExchangeProviderPrefix + res.Integration
	userData := exchangeIdentity(res)
	if err := a.triggerBeforeUserCreatedExternal(r, db, &userData, providerType); err != nil {
		return err
	}

	user, token, created, err := a.signInExchange(db, w, r, &userData, providerType, res)
	if err != nil {
		return exchangeError(err)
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
func (a *API) signInExchange(db *storage.Connection, w http.ResponseWriter, r *http.Request, userData *provider.UserProvidedData, providerType string, res *trustedtoken.Result) (*models.User, *AccessTokenResponse, bool, error) {
	var grantParams models.GrantParams
	grantParams.FillGrantParams(r)
	grantParams.SessionNotAfter = exchangeSessionEnd(time.Now(), res)

	var user *models.User
	var token *AccessTokenResponse
	var created bool
	err := db.Transaction(func(tx *storage.Connection) error {
		var terr error
		user, created, terr = a.exchangeUser(tx, r, userData, providerType, res)
		if terr != nil {
			return terr
		}
		token, terr = a.issueRefreshToken(r, w.Header(), tx, user, models.TokenExchange, grantParams)
		return terr
	})
	return user, token, created, err
}

// exchangeSessionEnd is when a session made now by this exchange stops working. It is stored as the
// session's not_after, which refreshing never moves, so the session ends that long after creation.
// A global session time box is checked separately on every refresh, so the shorter of the two wins.
func exchangeSessionEnd(now time.Time, res *trustedtoken.Result) *time.Time {
	end := now.Add(res.SessionLifetime)
	return &end
}

// exchangeUser finds or creates the user for the identity and writes the token's claims to it. No
// email is offered, so the account is never linked to an existing email, password or OAuth user.
func (a *API) exchangeUser(tx *storage.Connection, r *http.Request, userData *provider.UserProvidedData, providerType string, res *trustedtoken.Result) (*models.User, bool, error) {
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
	return user, decision == models.CreateAccount, nil
}

// errTenantMismatch means the user the identity resolves to belongs to another tenant than the
// token names. The identity key already holds the tenant, so this is a second line of defence: it
// stops an exchange from moving a user between tenants whatever else goes wrong.
var errTenantMismatch = errors.New("the user's stored tenant differs from the token's tenant")

// checkStoredTenant refuses an exchange whose token names a tenant other than the one stored on
// the user the identity resolves to. A user with no stored tenant yet takes the token's.
func checkStoredTenant(user *models.User, res *trustedtoken.Result) error {
	if res.Tenant == "" {
		return nil
	}
	stored, _ := user.AppMetaData["tenant"].(string)
	if stored != "" && stored != res.Tenant {
		return errTenantMismatch
	}
	return nil
}

func applyExchangeMetadata(tx *storage.Connection, user *models.User, res *trustedtoken.Result) error {
	if len(res.AppMetadata) > 0 {
		if err := user.UpdateAppMetaData(tx, res.AppMetadata); err != nil {
			return err
		}
	}
	if len(res.UserMetadata) > 0 {
		return user.UpdateUserMetaData(tx, res.UserMetadata)
	}
	return nil
}

func exchangeError(err error) error {
	if errors.Is(err, errTenantMismatch) {
		return apierrors.NewOAuthError("invalid_grant", "Invalid subject token").WithInternalError(err)
	}
	switch err.(type) {
	case *storage.CommitWithError, *HTTPError:
		return err
	default:
		return apierrors.NewOAuthError("server_error", "Internal Server Error").WithInternalError(err)
	}
}
