package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/golang-jwt/jwt/v5"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/require"
	"github.com/supatype/server/internal/auth/apierrors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/utilities"

	wbnprotocol "github.com/go-webauthn/webauthn/protocol"
)

const (
	stepUpSecret = "JBSWY3DPEHPK3PXP"
	stepUpCode   = "123456"
)

var factorTypes = []string{models.TOTP, models.Phone, models.WebAuthn}

// stepUpFactor is a verified factor and what it takes to answer its challenges.
type stepUpFactor struct {
	*models.Factor
	device *virtualAuthenticator
}

// stepUpAnswer is the body of a verify request, and the challenge it answers.
type stepUpAnswer struct {
	challengeID uuid.UUID
	body        map[string]any
}

func newStepUpRig(t *testing.T) *sessionRig {
	return newSessionRig(t, func(c *conf.GlobalConfiguration) {
		c.MFA.TOTP.VerifyEnabled = true
		c.MFA.Phone.VerifyEnabled = true
		c.MFA.WebAuthn.VerifyEnabled = true
	})
}

func (r *sessionRig) stepUpFactor(u *models.User, factorType string) *stepUpFactor {
	r.t.Helper()
	factor := models.NewFactor(u, factorType, factorType, models.FactorStateVerified)
	factor.Secret = stepUpSecret
	if factorType != models.WebAuthn {
		require.NoError(r.t, r.api.db.Create(factor))
		return &stepUpFactor{Factor: factor}
	}
	factor.Status = models.FactorStateUnverified.String()
	require.NoError(r.t, r.api.db.Create(factor))
	f := &stepUpFactor{Factor: factor, device: &virtualAuthenticator{rpID: "localhost", origin: "http://localhost"}}
	token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	require.Equal(r.t, http.StatusOK, r.verifyFactor(token.Token, f, r.registerDevice(token.Token, f)).Code)
	return f
}

func webAuthnBody(kind string, response json.RawMessage) map[string]any {
	body := map[string]any{"rpId": "localhost", "rpOrigins": []string{"http://localhost"}, "type": kind}
	if response != nil {
		body["credential_response"] = response
	}
	return body
}

// webAuthnChallenge asks for a challenge and reads its options into options.
func (r *sessionRig) webAuthnChallenge(token string, f *stepUpFactor, options any) uuid.UUID {
	r.t.Helper()
	w := r.do(http.MethodPost, "/factors/"+f.ID.String()+"/challenge", token, map[string]any{"webauthn": webAuthnBody("", nil)})
	require.Equal(r.t, http.StatusOK, w.Code, w.Body.String())
	out := ChallengeFactorResponse{WebAuthn: &WebAuthnChallengeData{CredentialOptions: options}}
	require.NoError(r.t, json.Unmarshal(w.Body.Bytes(), &out))
	return out.ID
}

func (r *sessionRig) registerDevice(token string, f *stepUpFactor) stepUpAnswer {
	r.t.Helper()
	options := &wbnprotocol.CredentialCreation{}
	id := r.webAuthnChallenge(token, f, options)
	created, err := f.device.createCredential(options)
	require.NoError(r.t, err)
	return stepUpAnswer{id, map[string]any{"webauthn": webAuthnBody("create", created.JSON)}}
}

// answer opens a challenge of the factor and prepares a right answer to it.
func (r *sessionRig) answer(token string, f *stepUpFactor) stepUpAnswer {
	r.t.Helper()
	if f.FactorType == models.WebAuthn {
		options := &wbnprotocol.CredentialAssertion{}
		id := r.webAuthnChallenge(token, f, options)
		signed, err := f.device.getAssertion(options, nil)
		require.NoError(r.t, err)
		return stepUpAnswer{id, map[string]any{"webauthn": webAuthnBody("request", signed.JSON)}}
	}
	code, err := totp.GenerateCode(stepUpSecret, time.Now().UTC())
	require.NoError(r.t, err)
	if f.FactorType == models.Phone {
		code = stepUpCode
	}
	challenge, err := f.CreatePhoneChallenge(utilities.GetIPAddress(httptest.NewRequest(http.MethodPost, "/", nil)), code, false, "", "")
	require.NoError(r.t, err)
	require.NoError(r.t, r.api.db.Create(challenge))
	return stepUpAnswer{challenge.ID, map[string]any{"code": code}}
}

func (r *sessionRig) verifyFactor(token string, f *stepUpFactor, answer stepUpAnswer) *httptest.ResponseRecorder {
	answer.body["challenge_id"] = answer.challengeID
	return r.do(http.MethodPost, "/factors/"+f.ID.String()+"/verify", token, answer.body)
}

func (r *sessionRig) removeFactor(u *models.User, factorID uuid.UUID) *httptest.ResponseRecorder {
	return r.do(http.MethodDelete, "/admin/users/"+u.ID.String()+"/factors/"+factorID.String(), r.sign(jwt.MapClaims{"role": "service_role"}), nil)
}

// whileLocked runs lock in a transaction, starts the requests one after another, each once the one
// before is waiting on a lock, and then lets them all go. It answers with their responses in order.
func (r *sessionRig) whileLocked(lock string, args []any, requests ...func() *httptest.ResponseRecorder) []*httptest.ResponseRecorder {
	r.t.Helper()
	done := make([]chan *httptest.ResponseRecorder, len(requests))
	require.NoError(r.t, r.api.db.Transaction(func(tx *storage.Connection) error {
		if err := tx.RawQuery(lock, args...).Exec(); err != nil {
			return err
		}
		for i, request := range requests {
			done[i] = make(chan *httptest.ResponseRecorder, 1)
			go func() { done[i] <- request() }()
			r.awaitLockWaiters(i + 1)
		}
		return nil
	}))
	responses := make([]*httptest.ResponseRecorder, len(requests))
	for i := range done {
		responses[i] = <-done[i]
	}
	return responses
}

const holdChallenge = "SELECT id FROM mfa_challenges WHERE id = ? FOR UPDATE"

// However many requests answer a challenge at the same moment, it raises a session once.
func TestAChallengeIsAnsweredOnce(t *testing.T) {
	for _, factorType := range factorTypes {
		t.Run(factorType, func(t *testing.T) {
			r := newStepUpRig(t)
			u := r.user("once@example.com")
			f := r.stepUpFactor(u, factorType)
			token, session := r.signIn(u, models.PasswordGrant, models.GrantParams{})
			answer := r.answer(token.Token, f)
			other := stepUpAnswer{answer.challengeID, map[string]any{}}
			for k, v := range answer.body {
				other.body[k] = v
			}
			w := r.whileLocked(holdChallenge, []any{answer.challengeID},
				func() *httptest.ResponseRecorder { return r.verifyFactor(token.Token, f, answer) },
				func() *httptest.ResponseRecorder { return r.verifyFactor(token.Token, f, other) },
			)
			require.Equal(t, http.StatusOK, w[0].Code, w[0].Body.String())
			require.Equal(t, http.StatusUnprocessableEntity, w[1].Code, w[1].Body.String())
			stored, computed := r.levelOf(u, session)
			require.Equal(t, []string{"aal2", "aal2"}, []string{stored, computed})
		})
	}
}

// A factor removed while its code is being checked raises nothing, and one removed just after lowers
// what it raised.
func TestAFactorRemovedDuringItsCheckLeavesNoRaisedSession(t *testing.T) {
	for _, factorType := range factorTypes {
		for _, removalFirst := range []bool{true, false} {
			name := factorType + " check first"
			if removalFirst {
				name = factorType + " removal first"
			}
			t.Run(name, func(t *testing.T) {
				r := newStepUpRig(t)
				u := r.user("removed@example.com")
				f := r.stepUpFactor(u, factorType)
				token, session := r.signIn(u, models.PasswordGrant, models.GrantParams{})
				answer := r.answer(token.Token, f)
				verify := func() *httptest.ResponseRecorder { return r.verifyFactor(token.Token, f, answer) }
				remove := func() *httptest.ResponseRecorder { return r.removeFactor(u, f.ID) }

				if removalFirst {
					w := r.whileLocked(holdChallenge, []any{answer.challengeID}, remove, verify)
					require.Equal(t, http.StatusOK, w[0].Code, w[0].Body.String())
					require.Equal(t, http.StatusNotFound, w[1].Code, w[1].Body.String())
					require.Equal(t, string(apierrors.ErrorCodeMFAFactorNotFound), responseErrorCode(w[1]))
				} else {
					w := r.whileLocked(holdChallenge, []any{answer.challengeID}, verify, remove)
					require.Equal(t, http.StatusOK, w[0].Code, w[0].Body.String())
					require.Equal(t, http.StatusOK, w[1].Code, w[1].Body.String())
				}
				require.Empty(t, r.reload(u).Factors)
				stored, computed := r.levelOf(u, session)
				require.Equal(t, []string{"aal1", "aal1"}, []string{stored, computed})
			})
		}
	}
}

// A WebAuthn factor registers a credential once. From then on it answers with that credential.
func TestAWebAuthnFactorAnswersWithItsOwnCredential(t *testing.T) {
	r := newStepUpRig(t)
	u := r.user("device@example.com")
	f := r.stepUpFactor(u, models.WebAuthn)
	token, session := r.signIn(u, models.PasswordGrant, models.GrantParams{})

	another := &stepUpFactor{Factor: f.Factor, device: &virtualAuthenticator{rpID: "localhost", origin: "http://localhost"}}
	w := r.verifyFactor(token.Token, another, r.registerDevice(token.Token, another))
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	stored, computed := r.levelOf(u, session)
	require.Equal(t, []string{"aal1", "aal1"}, []string{stored, computed})

	w = r.verifyFactor(token.Token, f, r.answer(token.Token, f))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// An unverified factor is verified by registering, not by another factor's credential.
func TestAnUnverifiedWebAuthnFactorMustRegister(t *testing.T) {
	r := newStepUpRig(t)
	u := r.user("second-device@example.com")
	f := r.stepUpFactor(u, models.WebAuthn)
	token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	unverified := models.NewWebAuthnFactor(u, "second")
	require.NoError(t, r.api.db.Create(unverified))

	w := r.verifyFactor(token.Token, &stepUpFactor{Factor: unverified}, r.answer(token.Token, &stepUpFactor{Factor: unverified, device: f.device}))
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	stored, err := models.FindFactorByFactorID(r.api.db, unverified.ID)
	require.NoError(t, err)
	require.True(t, stored.IsUnverified())
}

// Once a person has a verified factor, another one counts only when a session raised by the first
// verifies it, whenever it was enrolled.
func TestAnotherFactorIsVerifiedFromARaisedSession(t *testing.T) {
	r := newStepUpRig(t)
	u := r.user("another-factor@example.com")
	first := r.stepUpFactor(u, models.Phone)
	second := models.NewFactor(u, "second", models.TOTP, models.FactorStateUnverified)
	second.Secret = stepUpSecret
	require.NoError(t, r.api.db.Create(second))
	token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})

	added := &stepUpFactor{Factor: second}
	w := r.verifyFactor(token.Token, added, r.answer(token.Token, added))
	r.requireRefused(w, apierrors.ErrorCodeInsufficientAAL, "from a session at AAL1")

	raised := decodeToken(t, r.verifyFactor(token.Token, first, r.answer(token.Token, first)))
	w = r.verifyFactor(raised.Token, added, r.answer(raised.Token, added))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// Two sessions of one person that step up at once take turns. The first ends the other, which had not
// been raised yet, and that one is told so.
func TestTwoSessionsStepUpAtOnce(t *testing.T) {
	r := newStepUpRig(t)
	u := r.user("two-sessions@example.com")
	f := r.stepUpFactor(u, models.Phone)
	one, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	two, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	first, second := r.answer(one.Token, f), r.answer(two.Token, f)

	w := r.whileLocked("LOCK TABLE mfa_amr_claims IN SHARE MODE", nil,
		func() *httptest.ResponseRecorder { return r.verifyFactor(one.Token, f, first) },
		func() *httptest.ResponseRecorder { return r.verifyFactor(two.Token, f, second) },
	)
	require.Equal(t, http.StatusOK, w[0].Code, w[0].Body.String())
	r.requireRefused(w[1], apierrors.ErrorCodeSessionNotFound, "the session that ended")
}

// Two challenges of one factor opened at once are both opened.
func TestTwoChallengesOfOneFactorAtOnce(t *testing.T) {
	r := newStepUpRig(t)
	u := r.user("two-challenges@example.com")
	f := r.stepUpFactor(u, models.TOTP)
	token, _ := r.signIn(u, models.PasswordGrant, models.GrantParams{})
	open := func() *httptest.ResponseRecorder {
		return r.do(http.MethodPost, "/factors/"+f.ID.String()+"/challenge", token.Token, nil)
	}
	for _, w := range r.whileLocked("SELECT id FROM mfa_factors WHERE id = ? FOR NO KEY UPDATE", []any{f.ID}, open, open) {
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
}
