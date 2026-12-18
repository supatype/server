package modelhooks

import (
	"testing"
	"time"

	"github.com/supatype/server/internal/jwtsecret"
)

func TestAMarkMadeBeforeARotationVerifiesOnlyInsideTheWindow(t *testing.T) {
	expiry := time.Unix(2_000_000_000, 0)
	oldMark := NewRequestPathMarks("old-secret").Mint("posts")
	at := func(now time.Time) *RequestPathMarks {
		return NewRequestPathMarksFor(jwtsecret.New("new-secret", jwtsecret.FormatPrevious("old-secret", expiry), func() time.Time { return now }))
	}
	if table, ok := at(expiry.Add(-time.Second)).Verify(oldMark); !ok || table != "posts" {
		t.Errorf("inside the window the old mark must verify, got %q %v", table, ok)
	}
	if _, ok := at(expiry).Verify(oldMark); ok {
		t.Error("after the window the old mark must be refused")
	}
	// Minting always uses the current secret: a verifier holding only the current secret accepts it.
	newMark := at(expiry.Add(-time.Second)).Mint("posts")
	if _, ok := NewRequestPathMarks("new-secret").Verify(newMark); !ok {
		t.Error("a mark minted during the window must verify under the current secret alone")
	}
}
