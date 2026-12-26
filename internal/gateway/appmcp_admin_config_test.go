package gateway

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// The models answer reads the admin config through one short-lived cache: a second read inside the
// TTL does not ask the store again, a read after it does, and an unreadable config is nil.
func TestAdminConfigSourceCachesForTheTTLAndHidesErrors(t *testing.T) {
	calls := 0
	body, fail := []byte(`{"models":[]}`), false
	clock := time.Unix(0, 0)
	s := &adminConfigSource{
		stored: func(context.Context) ([]byte, error) {
			calls++
			if fail {
				return nil, errors.New("database unreachable")
			}
			return body, nil
		},
		path: filepath.Join(t.TempDir(), "missing.json"),
		now:  func() time.Time { return clock },
	}
	ctx := context.Background()
	if got := s.read(ctx); string(got) != string(body) || calls != 1 {
		t.Fatalf("first read = %q after %d calls, want the stored body after 1", got, calls)
	}
	clock = clock.Add(adminConfigCacheTTL - time.Millisecond)
	if s.read(ctx); calls != 1 {
		t.Fatalf("a read inside the TTL asked the store again: %d calls", calls)
	}
	clock, fail = clock.Add(time.Millisecond), true
	if got := s.read(ctx); got != nil || calls != 2 {
		t.Fatalf("an unreadable config after the TTL = %q after %d calls, want nil after 2", got, calls)
	}
}
