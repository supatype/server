package sessioncheck

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/studioauth"
)

type fakeStore struct {
	session *models.Session
	err     error
	aal     models.AuthenticatorAssuranceLevel
	aalErr  error
}

func (f fakeStore) FindSession(context.Context, uuid.UUID) (*models.Session, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.session == nil {
		return nil, models.SessionNotFoundError{}
	}
	return f.session, nil
}

func (f fakeStore) HighestPossibleAAL(context.Context, uuid.UUID) (models.AuthenticatorAssuranceLevel, error) {
	if f.aalErr != nil {
		return models.AAL1, f.aalErr
	}
	return f.aal, nil
}

var now = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func check(store Store, rules conf.SessionsConfiguration, sessionID string) error {
	return New(store, rules, func() time.Time { return now })(context.Background(), sessionID)
}

func liveSession(created time.Time) *models.Session {
	return &models.Session{ID: uuid.Must(uuid.NewV4()), CreatedAt: created}
}

func TestADeletedSessionEndsAccess(t *testing.T) {
	err := check(fakeStore{}, conf.SessionsConfiguration{}, uuid.Must(uuid.NewV4()).String())
	if !errors.Is(err, studioauth.ErrSessionEnded) {
		t.Fatalf("want ErrSessionEnded, got %v", err)
	}
}

func TestALiveSessionPasses(t *testing.T) {
	timebox := 24 * time.Hour
	store := fakeStore{session: liveSession(now.Add(-time.Hour))}
	if err := check(store, conf.SessionsConfiguration{Timebox: &timebox}, uuid.Must(uuid.NewV4()).String()); err != nil {
		t.Fatalf("a live session must pass, got %v", err)
	}
}

func TestASessionPastItsTimeboxEndsAccess(t *testing.T) {
	timebox := time.Hour
	store := fakeStore{session: liveSession(now.Add(-2 * time.Hour))}
	err := check(store, conf.SessionsConfiguration{Timebox: &timebox}, uuid.Must(uuid.NewV4()).String())
	if !errors.Is(err, studioauth.ErrSessionEnded) {
		t.Fatalf("want ErrSessionEnded for a timeboxed session, got %v", err)
	}
}

func TestAnInactiveSessionEndsAccess(t *testing.T) {
	idle := time.Hour
	store := fakeStore{session: liveSession(now.Add(-3 * time.Hour))}
	err := check(store, conf.SessionsConfiguration{InactivityTimeout: &idle}, uuid.Must(uuid.NewV4()).String())
	if !errors.Is(err, studioauth.ErrSessionEnded) {
		t.Fatalf("want ErrSessionEnded for an inactive session, got %v", err)
	}
}

func TestAMalformedSessionIDEndsAccess(t *testing.T) {
	err := check(fakeStore{session: liveSession(now)}, conf.SessionsConfiguration{}, "not-a-uuid")
	if !errors.Is(err, studioauth.ErrSessionEnded) {
		t.Fatalf("want ErrSessionEnded, got %v", err)
	}
}

func TestALookupFailureIsNotAVerdict(t *testing.T) {
	boom := errors.New("db down")
	err := check(fakeStore{err: boom}, conf.SessionsConfiguration{}, uuid.Must(uuid.NewV4()).String())
	if err == nil || errors.Is(err, studioauth.ErrSessionEnded) {
		t.Fatalf("a failed lookup must be an error that is not ErrSessionEnded, got %v", err)
	}
}

func lowAALRules() conf.SessionsConfiguration {
	allow := time.Hour
	return conf.SessionsConfiguration{AllowLowAAL: &allow}
}

func TestAUserWithoutASecondFactorKeepsALowAALSession(t *testing.T) {
	store := fakeStore{session: liveSession(now.Add(-2 * time.Hour)), aal: models.AAL1}
	if err := check(store, lowAALRules(), uuid.Must(uuid.NewV4()).String()); err != nil {
		t.Fatalf("a user who cannot reach AAL2 must keep an AAL1 session, got %v", err)
	}
}

func TestAStaleLowAALSessionEndsWhenTheUserCanDoBetter(t *testing.T) {
	store := fakeStore{session: liveSession(now.Add(-2 * time.Hour)), aal: models.AAL2}
	err := check(store, lowAALRules(), uuid.Must(uuid.NewV4()).String())
	if !errors.Is(err, studioauth.ErrSessionEnded) {
		t.Fatalf("want ErrSessionEnded for a stale AAL1 session of an AAL2 user, got %v", err)
	}
}

func TestADeletedUserEndsAccessUnderTheLowAALRule(t *testing.T) {
	store := fakeStore{session: liveSession(now), aalErr: models.UserNotFoundError{}}
	err := check(store, lowAALRules(), uuid.Must(uuid.NewV4()).String())
	if !errors.Is(err, studioauth.ErrSessionEnded) {
		t.Fatalf("want ErrSessionEnded, got %v", err)
	}
}

func TestAUserLookupFailureIsNotAVerdict(t *testing.T) {
	store := fakeStore{session: liveSession(now), aalErr: errors.New("db down")}
	err := check(store, lowAALRules(), uuid.Must(uuid.NewV4()).String())
	if err == nil || errors.Is(err, studioauth.ErrSessionEnded) {
		t.Fatalf("a failed user read must be an error that is not ErrSessionEnded, got %v", err)
	}
}
