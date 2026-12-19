package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"

	"github.com/supatype/server/internal/jwtsecret"
	"github.com/supatype/server/internal/txwrite"
)

func TestASessionSignedBeforeARotationIsAcceptedOnlyInsideTheWindow(t *testing.T) {
	const previous = "the-secret-before-the-rotation-32-chars-long"
	expiry := time.Unix(2_000_000_000, 0)
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u1", "role": txwrite.AppRole, "exp": expiry.Add(time.Hour).Unix(),
	}).SignedString([]byte(previous))
	if err != nil {
		t.Fatal(err)
	}
	signedIn := func(now time.Time) *appRefusal {
		secrets := jwtsecret.New(testJWTSecret, jwtsecret.FormatPrevious(previous, expiry), func() time.Time { return now })
		n := nestedAPI{secrets: secrets, wantAud: "authenticated", now: func() time.Time { return now }}
		req := httptest.NewRequest(http.MethodPost, "/nested/v1/posts", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		_, refusal := n.signedIn(req)
		return refusal
	}
	if refusal := signedIn(expiry.Add(-time.Minute)); refusal != nil {
		t.Errorf("inside the window the old session must be accepted, got %q", refusal.code)
	}
	if refusal := signedIn(expiry.Add(time.Minute)); refusal == nil {
		t.Error("after the window the old session must be refused")
	}
}
