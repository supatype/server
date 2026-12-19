package jwtsecret

import (
	"errors"
	"testing"
	"time"
)

func clockAt(t time.Time) func() time.Time { return func() time.Time { return t } }

func TestPreviousIsAcceptedInsideTheWindowAndRefusedAfter(t *testing.T) {
	expiry := time.Unix(2_000_000_000, 0)
	spec := FormatPrevious("old", expiry)

	inside := New("new", spec, clockAt(expiry.Add(-time.Second)))
	if got := inside.Accepted(); len(got) != 2 || got[0] != "new" || got[1] != "old" {
		t.Fatalf("inside the window want [new old], got %v", got)
	}
	atExpiry := New("new", spec, clockAt(expiry))
	if got := atExpiry.Accepted(); len(got) != 1 || got[0] != "new" {
		t.Fatalf("at the expiry instant want [new], got %v", got)
	}
	after := New("new", spec, clockAt(expiry.Add(time.Hour)))
	if got := after.Accepted(); len(got) != 1 || got[0] != "new" {
		t.Fatalf("after the window want [new], got %v", got)
	}
}

func TestMalformedPreviousIsIgnored(t *testing.T) {
	for _, spec := range []string{"", "old", "abc:old", "123:", ":old"} {
		got := New("new", spec, clockAt(time.Unix(0, 0))).Accepted()
		if len(got) != 1 {
			t.Errorf("spec %q: want only the current secret, got %v", spec, got)
		}
	}
}

func TestNoCurrentSecretAcceptsNothing(t *testing.T) {
	s := New("", FormatPrevious("old", time.Unix(2_000_000_000, 0)), clockAt(time.Unix(0, 0)))
	if len(s.Accepted()) != 0 || !s.Empty() {
		t.Fatal("a Set with no current secret must accept nothing, even with a live previous one")
	}
	if err := s.Try(func(string) error { return nil }); err == nil {
		t.Fatal("Try must fail with no secret")
	}
}

func TestTryReportsTheCurrentSecretsError(t *testing.T) {
	s := New("new", FormatPrevious("old", time.Unix(2_000_000_000, 0)), clockAt(time.Unix(0, 0)))
	errNew, errOld := errors.New("new failed"), errors.New("old failed")
	err := s.Try(func(secret string) error {
		if secret == "new" {
			return errNew
		}
		return errOld
	})
	if !errors.Is(err, errNew) {
		t.Fatalf("want the current secret's error, got %v", err)
	}
}
