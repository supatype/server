// Package sessioncheck answers whether the session a token was issued for is
// still live, for the gateway paths that must cut access when a user signs out,
// an admin revokes a session or the user is deleted.
//
// It reuses the auth models' session lookup and the same CheckValidity the
// refresh path runs, so a timed-out session cannot keep using an unexpired token.
package sessioncheck

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/gofrs/uuid"
	"github.com/pkg/errors"
	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
	"github.com/supatype/server/internal/studioauth"
)

// Store is what the check reads. The production value is backed by the auth
// database; a test supplies a fake, so no test needs a database.
type Store interface {
	// FindSession returns the session row, or an error satisfying
	// models.IsNotFoundError when there is none.
	FindSession(ctx context.Context, id uuid.UUID) (*models.Session, error)
	// HighestPossibleAAL is the user's best authenticator level. It is read only
	// when the low-AAL rule is configured.
	HighestPossibleAAL(ctx context.Context, userID uuid.UUID) (models.AuthenticatorAssuranceLevel, error)
}

// New builds the check from a store, the configured session rules and a clock.
func New(store Store, rules conf.SessionsConfiguration, now func() time.Time) studioauth.SessionCheck {
	validity := models.SessionValidityConfig{
		Timebox:           rules.Timebox,
		InactivityTimeout: rules.InactivityTimeout,
		AllowLowAAL:       rules.AllowLowAAL,
	}
	return func(ctx context.Context, sessionID string) error {
		id, err := uuid.FromString(sessionID)
		if err != nil {
			return studioauth.ErrSessionEnded
		}
		session, err := store.FindSession(ctx, id)
		if err != nil {
			if models.IsNotFoundError(err) {
				return studioauth.ErrSessionEnded
			}
			return fmt.Errorf("sessioncheck: find session: %w", err)
		}
		aal := models.AAL1
		if validity.AllowLowAAL != nil && *validity.AllowLowAAL != 0 {
			if aal, err = store.HighestPossibleAAL(ctx, session.UserID); err != nil {
				if models.IsNotFoundError(err) {
					return studioauth.ErrSessionEnded
				}
				return fmt.Errorf("sessioncheck: read user: %w", err)
			}
		}
		if session.CheckValidity(validity, now(), nil, aal) != models.SessionValid {
			return studioauth.ErrSessionEnded
		}
		return nil
	}
}

// DBStore reads sessions and users through the auth database connection.
type DBStore struct{ DB *storage.Connection }

// FindSession loads the row by primary key, without its associations.
func (s DBStore) FindSession(ctx context.Context, id uuid.UUID) (*models.Session, error) {
	session := &models.Session{}
	if err := s.DB.WithContext(ctx).Q().Where("id = ?", id).First(session); err != nil {
		if models.IsNotFoundError(err) || errors.Cause(err) == sql.ErrNoRows {
			return nil, models.SessionNotFoundError{}
		}
		return nil, err
	}
	return session, nil
}

// HighestPossibleAAL loads the user and derives their best level.
func (s DBStore) HighestPossibleAAL(ctx context.Context, userID uuid.UUID) (models.AuthenticatorAssuranceLevel, error) {
	user, err := models.FindUserByID(s.DB.WithContext(ctx), userID)
	if err != nil {
		return models.AAL1, err
	}
	return user.HighestPossibleAAL(), nil
}
