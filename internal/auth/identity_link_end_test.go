package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/provider"
	"github.com/supatype/server/internal/auth/storage"
)

func (r *sessionRig) startLink(accessToken string) *httptest.ResponseRecorder {
	return r.do(http.MethodGet, "/user/identities/authorize?provider=github&skip_http_redirect=true", accessToken, nil)
}

// A link that was started and not finished ends with the sessions of the account.
func TestIdentityLinkEndsWithTheSessions(t *testing.T) {
	for name, change := range accountChanges() {
		t.Run(name, func(t *testing.T) {
			r := newMailRig(t)
			r.githubAnswers("elsewhere@example.com")
			u := r.user("linker@example.com")
			token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
			var started struct{ URL string }
			require.NoError(t, json.Unmarshal(r.startLink(token.Token).Body.Bytes(), &started))
			requireDone(t, change(r, u))

			params := r.finishAtGithub(started.URL)
			require.Equal(t, string(apierrors.ErrorCodeBadOAuthState), params.Get("error_code"), "%v", params)
			_, err := models.FindIdentityByIdAndProvider(r.api.db, "77", "github")
			require.True(t, models.IsNotFoundError(err), "%v", err)
		})
	}
}

// Signing out of one session, or of all the others, ends a link that was started and not finished:
// nothing says which session started it, and it only has to be started again.
func TestIdentityLinkEndsWithAPartialSignOut(t *testing.T) {
	for _, scope := range []string{"local", "others"} {
		t.Run(scope, func(t *testing.T) {
			r := newMailRig(t)
			r.githubAnswers("elsewhere@example.com")
			u, other := r.user("linker@example.com"), r.user("other@example.com")
			token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
			othersToken, _ := r.signIn(other, models.PasswordGrant, models.GrantParams{})
			var started, othersLink struct{ URL string }
			require.NoError(t, json.Unmarshal(r.startLink(token.Token).Body.Bytes(), &started))
			require.NoError(t, json.Unmarshal(r.startLink(othersToken.Token).Body.Bytes(), &othersLink))
			requireDone(t, r.do(http.MethodPost, "/logout?scope="+scope, token.Token, nil))

			params := r.finishAtGithub(started.URL)
			require.Equal(t, string(apierrors.ErrorCodeBadOAuthState), params.Get("error_code"), "%v", params)
			params = r.finishAtGithub(othersLink.URL)
			require.Empty(t, params.Get("error_code"), "another user's link: %v", params)
		})
	}
}

// Linking adds a way to sign in, so it asks for the level the account can give.
func TestIdentityLinkNeedsTheSecondFactor(t *testing.T) {
	r := newMailRig(t)
	u := r.user("linker@example.com")
	token, session := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	require.Equal(t, http.StatusOK, r.startLink(token.Token).Code)
	factor := models.NewFactor(u, "app", models.TOTP, models.FactorStateVerified)
	require.NoError(t, r.api.db.Create(factor))

	r.requireRefused(r.startLink(token.Token), apierrors.ErrorCodeInsufficientAAL, "provider link")
	idToken := map[string]any{"id_token": "unread", "provider": "google", "link_identity": true}
	r.requireRefused(r.do(http.MethodPost, "/token?grant_type=id_token", token.Token, idToken), apierrors.ErrorCodeInsufficientAAL, "ID token link")

	require.NoError(t, session.UpdateAALAndAssociatedFactor(r.api.db, models.AAL2, &factor.ID))
	require.Equal(t, http.StatusOK, r.startLink(token.Token).Code)
}

// The account is read again when the link finishes, whatever it was when the request began.
func TestIdentityLinkReadsTheAccountAgain(t *testing.T) {
	r := newMailRig(t)
	data := &provider.UserProvidedData{
		Emails:   []provider.Email{{Email: "linker@example.com", Verified: true, Primary: true}},
		Metadata: &provider.Claims{Subject: "subject-1", Email: "linker@example.com", EmailVerified: true},
	}
	link := func(ctx context.Context, u *models.User) error {
		return r.api.db.Transaction(func(tx *storage.Connection) error {
			_, err := r.api.linkIdentityToUser(httptest.NewRequest(http.MethodGet, "/callback", nil), withTargetUser(ctx, u), tx, data, "github")
			return err
		})
	}
	requireCode := func(err error, code apierrors.ErrorCode) {
		t.Helper()
		var refused *apierrors.HTTPError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, code, refused.ErrorCode)
	}
	banned, deleted := r.user("banned@example.com"), r.user("deleted@example.com")
	require.NoError(t, r.reload(banned).Ban(r.api.db, time.Hour))
	require.NoError(t, r.reload(deleted).SoftDeleteUser(r.api.db, ""))
	requireCode(link(context.Background(), banned), apierrors.ErrorCodeUserBanned)
	requireCode(link(context.Background(), deleted), apierrors.ErrorCodeUserNotFound)

	signedOut := r.user("signedout@example.com")
	_, session := r.signIn(signedOut, models.PasswordGrant, models.GrantParams{})
	ctx := withSession(context.Background(), session)
	require.NoError(t, models.LogoutSession(r.api.db, session.ID))
	requireCode(link(ctx, signedOut), apierrors.ErrorCodeSessionNotFound)
	require.NoError(t, link(context.Background(), signedOut))
}
