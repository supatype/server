package auth

import (
	"net/http"
	"net/http/httptest"

	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/provider"
	"github.com/supatype/server/internal/auth/storage"
)

// The claims an identity is found and trusted by are the server's alone.
// Everything the client sent stays in user_metadata.
func (ts *ConfirmationTestSuite) TestClientDataDoesNotSetReservedIdentityClaims() {
	data := map[string]interface{}{
		"email": "other@example.com", "email_verified": true, "phone": "15550001111",
		"phone_verified": true, "sub": "someone-else", "iss": "https://issuer.example.com", "nickname": "kept",
	}
	for path, body := range map[string]map[string]interface{}{
		"/signup": {"phone": pendingPhone, "password": signupPassword, "data": data},
		"/otp":    {"phone": pendingPhone, "data": data},
	} {
		ts.SetupTest()
		ts.Config.Sms.Autoconfirm = path == "/signup"
		ts.ok(path, body)

		u, err := models.FindUserByPhoneAndAudience(ts.API.db, pendingPhone, ts.Config.JWT.Aud)
		ts.Require().NoError(err)
		ts.Require().Len(u.Identities, 1)
		claims := u.Identities[0].IdentityData
		ts.Equal(u.ID.String(), claims["sub"], path)
		ts.Nil(claims["email"], path)
		ts.Nil(claims["phone"], path)
		ts.Nil(claims["iss"], path)
		ts.Equal(false, claims["email_verified"], path)
		ts.Equal(false, claims["phone_verified"], path)
		ts.Equal("kept", claims["nickname"], path)
		ts.Equal("other@example.com", u.UserMetaData["email"], path)
	}
}

func (ts *ConfirmationTestSuite) TestProviderSignInGetsItsOwnAccount() {
	ts.Config.Sms.Autoconfirm = true
	signedUp := ts.ok("/signup", map[string]interface{}{
		"phone": pendingPhone, "password": signupPassword,
		"data": map[string]interface{}{"email": pendingEmail},
	})

	var user *models.User
	ts.Require().NoError(ts.API.db.Transaction(func(tx *storage.Connection) error {
		var err error
		_, user, err = ts.API.createAccountFromExternalIdentity(tx, httptest.NewRequest(http.MethodGet, "/callback", nil), &provider.UserProvidedData{
			Metadata: &provider.Claims{Subject: "google-sub", Email: pendingEmail, EmailVerified: true},
			Emails:   []provider.Email{{Email: pendingEmail, Verified: true, Primary: true}},
		}, "google", false)
		return err
	}))
	ts.NotEqual(signedUp["user"].(map[string]interface{})["id"], user.ID.String())
}
