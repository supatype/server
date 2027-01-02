package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/crypto"
	"github.com/supatype/server/internal/auth/mailer/mockclient"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
)

// newMailRig is a session rig whose emails go nowhere, with email links and manual linking on.
func newMailRig(t *testing.T) *sessionRig {
	t.Helper()
	api, config, err := setupAPIForTest(WithMailer(&mockclient.MockMailer{}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = api.db.Close() })
	require.NoError(t, models.TruncateAll(api.db))
	config.External.Email.Enabled = true
	config.Mailer.Autoconfirm = false
	config.SMTP.MaxFrequency = 0
	config.Security.ManualLinkingEnabled = true
	return &sessionRig{t: t, api: api, config: config}
}

func (r *sessionRig) serviceRole() string { return r.sign(jwt.MapClaims{"role": "service_role"}) }

// githubAnswers stands in for GitHub, where the person signing in holds email.
func (r *sessionRig) githubAnswers(email string) {
	answers := map[string]any{
		"/login/oauth/access_token": map[string]any{"access_token": "token", "expires_in": 1000},
		"/api/v3/user":              map[string]any{"id": 77, "name": "Person"},
		"/api/v3/user/emails":       []map[string]any{{"email": email, "primary": true, "verified": true}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answers[req.URL.Path])
	}))
	r.t.Cleanup(server.Close)
	r.config.External.Github.URL = server.URL
}

// redirectParams is every parameter of a redirect, from its query and its fragment.
func (r *sessionRig) redirectParams(w *httptest.ResponseRecorder) url.Values {
	r.t.Helper()
	location, err := url.Parse(w.Header().Get("Location"))
	require.NoError(r.t, err)
	params, err := url.ParseQuery(location.Fragment)
	require.NoError(r.t, err)
	for name, values := range location.Query() {
		params[name] = values
	}
	return params
}

// finishAtGithub comes back from GitHub for the sign-in or link that sent the browser to location.
func (r *sessionRig) finishAtGithub(location string) url.Values {
	r.t.Helper()
	started, err := url.Parse(location)
	require.NoError(r.t, err)
	return r.redirectParams(r.do(http.MethodGet, "/callback?code=c&state="+started.Query().Get("state"), "", nil))
}

const mailRigVerifier = "a-code-verifier-of-at-least-forty-three-characters"

// pkceBody is body with the challenge of mailRigVerifier.
func pkceBody(body map[string]any) map[string]any {
	sum := sha256.Sum256([]byte(mailRigVerifier))
	body["code_challenge"], body["code_challenge_method"] = base64.RawURLEncoding.EncodeToString(sum[:]), "s256"
	return body
}

// recoveryLink asks for a PKCE recovery email and returns the path its link opens.
func (r *sessionRig) recoveryLink(u *models.User) string {
	r.t.Helper()
	w := r.do(http.MethodPost, "/recover", "", pkceBody(map[string]any{"email": u.GetEmail()}))
	require.Equal(r.t, http.StatusOK, w.Code, w.Body.String())
	return "/verify?type=recovery&token=" + r.reload(u).RecoveryToken
}

// recoveryCode opens a PKCE recovery link and returns the sign-in code it gives.
func (r *sessionRig) recoveryCode(u *models.User) string {
	r.t.Helper()
	params := r.redirectParams(r.do(http.MethodGet, r.recoveryLink(u), "", nil))
	require.NotEmpty(r.t, params.Get("code"), "%v", params)
	return params.Get("code")
}

func (r *sessionRig) redeemCode(code string) *httptest.ResponseRecorder {
	return r.do(http.MethodPost, "/token?grant_type=pkce", "", map[string]any{"auth_code": code, "code_verifier": mailRigVerifier})
}

// hookWritingUserRows is an HTTP hook service that stores a row referring to the user before it
// answers, over its own connection. It returns the service's address and a count of its rows.
func (r *sessionRig) hookWritingUserRows() (string, func() int) {
	db := r.api.db
	require.NoError(r.t, db.RawQuery("create table if not exists auth.hook_rows (user_id uuid references auth.users(id) on delete cascade)").Exec())
	r.t.Cleanup(func() { _ = db.RawQuery("drop table auth.hook_rows").Exec() })
	store := func(userID string) error {
		return db.Transaction(func(tx *storage.Connection) error {
			if err := tx.RawQuery("set local lock_timeout = '2s'").Exec(); err != nil {
				return err
			}
			return tx.RawQuery("insert into auth.hook_rows values (?)", userID).Exec()
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		var in struct {
			UserID string              `json:"user_id"`
			User   struct{ ID string } `json:"user"`
			Claims map[string]any      `json:"claims"`
		}
		_ = json.Unmarshal(raw, &in)
		w.Header().Set("Content-Type", "application/json")
		if err := store(in.UserID + in.User.ID); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"claims": in.Claims})
	}))
	r.t.Cleanup(server.Close)
	return server.URL, func() int {
		var rows struct {
			Count int `db:"count"`
		}
		require.NoError(r.t, db.RawQuery("select count(*) as count from auth.hook_rows").First(&rows))
		return rows.Count
	}
}

func useHook(h *conf.ExtensibilityPointConfiguration, uri string) {
	h.Enabled, h.URI = true, uri
	h.HTTPHookSecrets = conf.HTTPHookSecrets{"v1,whsec_aWxpa2VzdXBhYmFzZXZlcnltdWNoYW5kaWhvcGV5b3Vkb3Rvbw=="}
}

// A hook service can store rows that refer to the user it was called about.
func TestHookServiceCanStoreRowsForTheUser(t *testing.T) {
	r := newMailRig(t)
	r.githubAnswers("invited@example.com")
	uri, rows := r.hookWritingUserRows()
	useHook(&r.config.Hook.CustomAccessToken, uri)

	u := r.user("hooked@example.com")
	require.Equal(t, http.StatusOK, r.do(http.MethodPost, "/recover", "", map[string]any{"email": u.GetEmail()}).Code)
	w := r.do(http.MethodPost, "/verify", "", map[string]any{"type": "recovery", "token_hash": r.reload(u).RecoveryToken})
	require.Equal(t, http.StatusOK, w.Code, "email link: %s", w.Body.String())

	w = r.redeemCode(r.recoveryCode(u))
	require.Equal(t, http.StatusOK, w.Code, "sign-in code: %s", w.Body.String())

	w = r.do(http.MethodPost, "/invite", r.serviceRole(), map[string]any{"email": "invited@example.com"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	invited, err := models.FindUserByEmailAndAudience(r.api.db, "invited@example.com", r.config.JWT.Aud)
	require.NoError(t, err)
	w = r.do(http.MethodGet, "/authorize?provider=github&invite_token="+invited.ConfirmationToken, "", nil)
	accepted := r.finishAtGithub(w.Header().Get("Location"))
	require.NotEmpty(t, accepted.Get("access_token"), "invite: %v", accepted)
	require.Equal(t, 3, rows())
}

// The same holds for the service that sends the emails, when an account nobody confirmed is invited.
func TestEmailHookCanStoreRowsForAnInvitedUser(t *testing.T) {
	r := newMailRig(t)
	w := r.do(http.MethodPost, "/signup", "", map[string]any{"email": "waiting@example.com", "password": sessionRulesPassword})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	uri, rows := r.hookWritingUserRows()
	useHook(&r.config.Hook.SendEmail, uri)

	w = r.do(http.MethodPost, "/invite", r.serviceRole(), map[string]any{"email": "waiting@example.com"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, 1, rows())
}

// A change of phone number finishes beside a request that refers to the user and then updates them.
func TestPhoneChangeBesideAnotherUpdateOfTheUser(t *testing.T) {
	r := newMailRig(t)
	const phone, otp = "447700900123", "123456"
	u := r.user("phone@example.com")
	now := time.Now()
	u.PhoneChange, u.PhoneChangeSentAt, u.PhoneChangeToken = phone, &now, crypto.GenerateTokenHash(phone, otp)
	require.NoError(t, r.api.db.UpdateOnly(u, "phone_change", "phone_change_sent_at", "phone_change_token"))
	require.NoError(t, models.CreateOneTimeToken(r.api.db, u.ID, phone, u.PhoneChangeToken, models.PhoneChangeToken))

	done := make(chan *httptest.ResponseRecorder, 1)
	require.NoError(t, r.api.db.Transaction(func(tx *storage.Connection) error {
		session, err := models.NewSession(u.ID, nil)
		if err != nil {
			return err
		}
		if err := tx.Create(session); err != nil {
			return err
		}
		go func() {
			done <- r.do(http.MethodPost, "/verify", "", map[string]any{"type": phoneChangeVerification, "phone": phone, "token": otp})
		}()
		r.awaitLockWaiter()
		u.LastSignInAt = &now
		return u.UpdateLastSignInAt(tx)
	}))
	w := <-done
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, phone, r.reload(u).GetPhone())
}
