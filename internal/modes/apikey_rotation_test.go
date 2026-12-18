package modes

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/supatype/server/internal/jwtsecret"
)

const rotatedFrom = "the-secret-before-the-rotation-32-chars-long"

// rotationAt is the secrets a gateway holds right after a rotation, read at the instant now.
func rotationAt(now, expiry time.Time) jwtsecret.Set {
	return jwtsecret.New(testSecret, jwtsecret.FormatPrevious(rotatedFrom, expiry), func() time.Time { return now })
}

func TestAKeySignedBeforeARotationWorksInsideTheWindowAndNotAfter(t *testing.T) {
	expiry := time.Unix(2_000_000_000, 0)
	oldKey := signKey(t, rotatedFrom, "anon")
	newKey := signKey(t, testSecret, "anon")

	inside := rotationAt(expiry.Add(-time.Minute), expiry)
	if got := APIKeyRoleFromToken(oldKey, inside); got != "anon" {
		t.Errorf("inside the window the old key must verify, got role %q", got)
	}
	if got := APIKeyRoleFromToken(newKey, inside); got != "anon" {
		t.Errorf("inside the window the new key must verify, got role %q", got)
	}

	after := rotationAt(expiry.Add(time.Second), expiry)
	if got := APIKeyRoleFromToken(oldKey, after); got != "" {
		t.Errorf("after the window the old key must be refused, got role %q", got)
	}
	if got := APIKeyRoleFromToken(newKey, after); got != "anon" {
		t.Errorf("after the window the new key must still verify, got role %q", got)
	}
}

func TestTheMiddlewareRefusesAnOldKeyOnceTheWindowCloses(t *testing.T) {
	expiry := time.Unix(2_000_000_000, 0)
	oldKey := signKey(t, rotatedFrom, "anon")
	status := func(now time.Time) int {
		h := APIKeyMiddleware(rotationAt(now, expiry), okHandler())
		req := httptest.NewRequest(http.MethodGet, "/rest/v1/posts", nil)
		req.Header.Set("apikey", oldKey)
		return serve(h, req).Code
	}
	if got := status(expiry.Add(-time.Second)); got != http.StatusOK {
		t.Errorf("inside the window: status %d, want 200", got)
	}
	if got := status(expiry); got != http.StatusUnauthorized {
		t.Errorf("at the expiry: status %d, want 401", got)
	}
}
