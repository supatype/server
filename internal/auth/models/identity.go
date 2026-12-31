package models

import (
	"database/sql"
	"strings"
	"time"

	"github.com/gobuffalo/pop/v6"
	"github.com/gofrs/uuid"
	"github.com/pkg/errors"
	"github.com/supatype/server/internal/auth/storage"
)

type Identity struct {
	// The two JSON names are swapped relative to the Go fields, deliberately:
	// client libraries expect identity_id to be the row id and id to be the
	// provider's own identifier. Correcting it would be a breaking change to
	// every client.
	ID           uuid.UUID          `json:"identity_id" db:"id"`
	ProviderID   string             `json:"id" db:"provider_id"`
	UserID       uuid.UUID          `json:"user_id" db:"user_id"`
	IdentityData JSONMap            `json:"identity_data,omitempty" db:"identity_data"`
	Provider     string             `json:"provider" db:"provider"`
	LastSignInAt *time.Time         `json:"last_sign_in_at,omitempty" db:"last_sign_in_at"`
	CreatedAt    time.Time          `json:"created_at" db:"created_at"`
	UpdatedAt    time.Time          `json:"updated_at" db:"updated_at"`
	Email        storage.NullString `json:"email,omitempty" db:"email" rw:"r"`
}

func (Identity) TableName() string {
	tableName := "identities"
	return tableName
}

// identitiesOldestFirst orders a user's identities by when they were linked,
// the id breaking a tie, so the first is the same on every read.
const identitiesOldestFirst = "created_at asc, id asc"

// GetEmail returns the user's email as a string
func (i *Identity) GetEmail() string {
	return string(i.Email)
}

// IsEmailVerified reports whether the provider verified the identity's email address.
func (i *Identity) IsEmailVerified() bool {
	verified, _ := i.IdentityData["email_verified"].(bool)
	return verified
}

// NewIdentity returns an identity associated to the user's id.
func NewIdentity(user *User, provider string, identityData map[string]interface{}) (*Identity, error) {
	providerId, ok := identityData["sub"]
	if !ok {
		return nil, errors.New("error missing provider id")
	}
	now := time.Now()

	identity := &Identity{
		ProviderID:   providerId.(string),
		UserID:       user.ID,
		IdentityData: identityData,
		Provider:     provider,
		LastSignInAt: &now,
	}
	if email, ok := identityData["email"]; ok {
		identity.Email = storage.NullString(email.(string))
	}

	return identity, nil
}

func (i *Identity) BeforeCreate(tx *pop.Connection) error {
	return i.BeforeUpdate(tx)
}

func (i *Identity) BeforeUpdate(tx *pop.Connection) error {
	if _, ok := i.IdentityData["email"]; ok {
		i.IdentityData["email"] = strings.ToLower(i.IdentityData["email"].(string))
	}
	return nil
}

func (i *Identity) IsForSSOProvider() bool {
	return strings.HasPrefix(i.Provider, "sso:")
}

// FindIdentityById searches for an identity with the matching id and provider given.
func FindIdentityByIdAndProvider(tx *storage.Connection, providerId, provider string) (*Identity, error) {
	identity := &Identity{}
	if err := tx.Q().Where("provider_id = ? AND provider = ?", providerId, provider).First(identity); err != nil {
		if errors.Cause(err) == sql.ErrNoRows {
			return nil, IdentityNotFoundError{}
		}
		return nil, errors.Wrap(err, "error finding identity")
	}
	return identity, nil
}

// FindIdentitiesByUserID returns all identities associated to a user ID, oldest
// first, so a caller that falls back to the first suitable one picks the same
// identity whatever order the rows are stored in.
func FindIdentitiesByUserID(tx *storage.Connection, userID uuid.UUID) ([]*Identity, error) {
	identities := []*Identity{}
	if err := tx.Q().Where("user_id = ?", userID).Order(identitiesOldestFirst).All(&identities); err != nil {
		if errors.Cause(err) == sql.ErrNoRows {
			return identities, nil
		}
		return nil, errors.Wrap(err, "error finding identities")
	}
	return identities, nil
}

// loadIdentitiesForUsers fills Identities on every user with one query for the
// whole slice, rather than one per user. A user with no identities gets an empty
// list, so the JSON says `[]` and not `null`.
func loadIdentitiesForUsers(tx *storage.Connection, users []*User) error {
	if len(users) == 0 {
		return nil
	}

	byUser := make(map[uuid.UUID]*User, len(users))
	ids := make([]string, 0, len(users))
	for _, u := range users {
		u.Identities = []Identity{}
		byUser[u.ID] = u
		ids = append(ids, u.ID.String())
	}

	// One array parameter rather than IN (?, ?, ...): a page of any size binds
	// one value, never nearing Postgres's limit on bind parameters.
	identities := []Identity{}
	if err := tx.Q().Where("user_id = ANY(?::uuid[])", ids).Order(identitiesOldestFirst).All(&identities); err != nil {
		return errors.Wrap(err, "error finding identities")
	}
	for _, identity := range identities {
		u := byUser[identity.UserID]
		u.Identities = append(u.Identities, identity)
	}
	return nil
}

// FindProvidersByUser returns all providers associated to a user, oldest
// identity first. The first is recorded as the user's primary provider, so the
// order must not depend on where the rows happen to sit in the table.
func FindProvidersByUser(tx *storage.Connection, user *User) ([]string, error) {
	identities := []Identity{}
	providerExists := map[string]bool{}
	providers := make([]string, 0)
	if err := tx.Q().Select("provider").Where("user_id = ?", user.ID).Order(identitiesOldestFirst).All(&identities); err != nil {
		if errors.Cause(err) == sql.ErrNoRows {
			return providers, nil
		}
		return nil, errors.Wrap(err, "error finding providers")
	}
	for _, identity := range identities {
		if _, ok := providerExists[identity.Provider]; !ok {
			providers = append(providers, identity.Provider)
			providerExists[identity.Provider] = true
		}
	}
	return providers, nil
}

// UpdateIdentityData sets all identity_data from a map of updates,
// ensuring that it doesn't override attributes that are not
// in the provided map.
func (i *Identity) UpdateIdentityData(tx *storage.Connection, updates map[string]interface{}) error {
	if i.IdentityData == nil {
		i.IdentityData = updates
	} else {
		for key, value := range updates {
			if value != nil {
				i.IdentityData[key] = value
			} else {
				delete(i.IdentityData, key)
			}
		}
	}
	// pop doesn't support updates on tables with composite primary keys so we use a raw query here.
	return tx.RawQuery(
		"update "+(&pop.Model{Value: Identity{}}).TableName()+" set identity_data = ? where id = ?",
		i.IdentityData,
		i.ID,
	).Exec()
}
