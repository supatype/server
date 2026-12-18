package objstore

import (
	"sync"
	"testing"
	"time"

	"github.com/supatype/server/internal/jwtsecret"
)

// afterRotation is a store whose current secret is new-secret and whose previous secret is the
// package's test secret, valid until expiry.
func afterRotation(expiry time.Time) *store {
	return &store{
		jwtSecret:    []byte("new-secret"),
		previousSpec: jwtsecret.FormatPrevious(secret, expiry),
		mu:           &sync.RWMutex{},
	}
}

func TestASignedURLMadeBeforeARotationVerifiesOnlyInsideTheWindow(t *testing.T) {
	old := &store{jwtSecret: []byte(secret), mu: &sync.RWMutex{}}
	urlToken := old.signToken(signedPayload{B: "private", P: "a.png", Exp: time.Now().Add(time.Hour).Unix()})

	inside := afterRotation(time.Now().Add(time.Minute))
	if _, ok := inside.verifyToken(urlToken); !ok {
		t.Error("inside the window the old signed URL must verify")
	}
	if _, ok := afterRotation(time.Now().Add(-time.Second)).verifyToken(urlToken); ok {
		t.Error("after the window the old signed URL must be refused")
	}
	fresh := inside.signToken(signedPayload{B: "private", P: "a.png", Exp: time.Now().Add(time.Hour).Unix()})
	alone := &store{jwtSecret: []byte("new-secret"), mu: &sync.RWMutex{}}
	if _, ok := alone.verifyToken(fresh); !ok {
		t.Error("a URL signed during the window must be signed with the current secret")
	}
}

func TestABearerTokenMadeBeforeARotationVerifiesOnlyInsideTheWindow(t *testing.T) {
	oldToken := serviceToken(t)
	if afterRotation(time.Now().Add(time.Minute)).parseJWT(oldToken) == nil {
		t.Error("inside the window the old bearer token must verify")
	}
	if afterRotation(time.Now().Add(-time.Second)).parseJWT(oldToken) != nil {
		t.Error("after the window the old bearer token must be refused")
	}
}
