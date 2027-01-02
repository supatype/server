package models

import (
	"database/sql"
	"encoding/base64"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gobuffalo/pop/v6"
	"github.com/gofrs/uuid"
	"github.com/pkg/errors"
	"github.com/supatype/server/internal/auth/crypto"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
)

type AuthenticatorAssuranceLevel int

const (
	AAL1 AuthenticatorAssuranceLevel = iota
	AAL2
	AAL3
)

func (aal AuthenticatorAssuranceLevel) String() string {
	switch aal {
	case AAL1:
		return "aal1"
	case AAL2:
		return "aal2"
	case AAL3:
		return "aal3"
	default:
		return ""
	}
}

func (aal AuthenticatorAssuranceLevel) PointerString() *string {
	value := aal.String()

	return &value
}

// CompareAAL returns 0 if both AAL levels are equal, > 0 if A is a higher level than B or < 0 if A is a lower level than B.
func CompareAAL(a, b AuthenticatorAssuranceLevel) int {
	return strings.Compare(a.String(), b.String())
}

func ParseAAL(value *string) AuthenticatorAssuranceLevel {
	if value == nil {
		return AAL1
	}

	switch *value {
	case AAL1.String():
		return AAL1

	case AAL2.String():
		return AAL2

	case AAL3.String():
		return AAL3
	}

	return AAL1
}

// AMREntry represents a method that a user has logged in together with the corresponding time
type AMREntry struct {
	Method    string `json:"method"`
	Timestamp int64  `json:"timestamp"`
	Provider  string `json:"provider,omitempty"`
}

type Session struct {
	ID     uuid.UUID `json:"-" db:"id"`
	UserID uuid.UUID `json:"user_id" db:"user_id"`

	// NotAfter is overriden by timeboxed sessions.
	NotAfter *time.Time `json:"not_after,omitempty" db:"not_after"`

	CreatedAt time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt time.Time  `json:"updated_at" db:"updated_at"`
	FactorID  *uuid.UUID `json:"factor_id" db:"factor_id"`
	AMRClaims []AMRClaim `json:"amr,omitempty" has_many:"amr_claims"`
	AAL       *string    `json:"aal" db:"aal"`

	RefreshedAt *time.Time `json:"refreshed_at,omitempty" db:"refreshed_at"`
	UserAgent   *string    `json:"user_agent,omitempty" db:"user_agent"`
	IP          *string    `json:"ip,omitempty" db:"ip"`

	Tag           *string    `json:"tag" db:"tag"`
	OAuthClientID *uuid.UUID `json:"oauth_client_id" db:"oauth_client_id"`
	Scopes        *string    `json:"scopes,omitempty" db:"scopes"`     // OAuth scopes granted for this session
	Resource      *string    `json:"resource,omitempty" db:"resource"` // RFC 8707 resource the session was authorised for

	RefreshTokenHmacKey *string `json:"-" db:"refresh_token_hmac_key"`
	RefreshTokenCounter *int64  `json:"-" db:"refresh_token_counter"`
}

func (Session) TableName() string {
	tableName := "sessions"
	return tableName
}

// IsRecovery reports whether any sign-in of this session was a recovery one. The session's AMR
// claims must be loaded.
func (s *Session) IsRecovery() bool {
	for _, claim := range s.AMRClaims {
		method, err := ParseAuthenticationMethod(claim.GetAuthenticationMethod())
		if err == nil && method.IsRecovery() {
			return true
		}
	}
	return false
}

// IsOAuthClientSession reports whether the session was opened by an OAuth client.
func (s *Session) IsOAuthClientSession() bool {
	return s.OAuthClientID != nil && *s.OAuthClientID != uuid.Nil
}

func (s *Session) GetRefreshTokenHmacKey(dbEncryption conf.DatabaseEncryptionConfiguration) ([]byte, bool, error) {
	if s.RefreshTokenHmacKey == nil {
		return nil, false, nil
	}

	if es := crypto.ParseEncryptedString(*s.RefreshTokenHmacKey); es != nil {
		bytes, err := es.Decrypt(s.ID.String(), dbEncryption.DecryptionKeys)
		if err != nil {
			return nil, false, err
		}

		hmacKey, err := base64.RawURLEncoding.DecodeString(string(bytes))
		if err != nil {
			return nil, false, err
		}

		return hmacKey, dbEncryption.Encrypt && es.ShouldReEncrypt(dbEncryption.EncryptionKeyID), nil
	}

	hmacKey, err := base64.RawURLEncoding.DecodeString(*s.RefreshTokenHmacKey)
	if err != nil {
		return nil, false, err
	}

	return hmacKey, dbEncryption.Encrypt, nil
}

func (s *Session) LastRefreshedAt(refreshTokenTime *time.Time) time.Time {
	refreshedAt := s.RefreshedAt

	if refreshedAt == nil || refreshedAt.IsZero() {
		if refreshTokenTime != nil {
			rtt := *refreshTokenTime

			if rtt.IsZero() {
				return s.CreatedAt
			} else if rtt.After(s.CreatedAt) {
				return rtt
			}
		}

		return s.CreatedAt
	}

	return *refreshedAt
}

func (s *Session) UpdateOnlyRefreshInfo(tx *storage.Connection) error {
	// TODO(kangmingtay): The underlying database type uses timestamp without timezone,
	// so we need to convert the value to UTC before updating it.
	// In the future, we should add a migration to update the type to contain the timezone.
	*s.RefreshedAt = s.RefreshedAt.UTC()
	return tx.UpdateOnly(s, "refreshed_at", "user_agent", "ip")
}

func (s *Session) UpdateOnlyRefreshToken(tx *storage.Connection) error {
	return tx.UpdateOnly(s, "refresh_token_counter")
}

func (s *Session) ReEncryptRefreshTokenHmacKey(tx *storage.Connection, dbEncryption conf.DatabaseEncryptionConfiguration) error {
	key, _, err := s.GetRefreshTokenHmacKey(dbEncryption)
	if err != nil {
		return err
	}

	es, err := crypto.NewEncryptedString(s.ID.String(), []byte(base64.RawURLEncoding.EncodeToString(key)), dbEncryption.EncryptionKeyID, dbEncryption.EncryptionKey)
	if err != nil {
		return err
	}

	encryptedValue := es.String()
	s.RefreshTokenHmacKey = &encryptedValue

	return tx.UpdateOnly(s, "refresh_token_hmac_key")
}

type SessionValidityReason = int

const (
	SessionValid        SessionValidityReason = iota
	SessionPastNotAfter                       = iota
	SessionPastTimebox                        = iota
	SessionTimedOut                           = iota
	SessionLowAAL                             = iota
)

type SessionValidityConfig struct {
	Timebox           *time.Duration
	InactivityTimeout *time.Duration
	AllowLowAAL       *time.Duration
}

func (s *Session) CheckValidity(config SessionValidityConfig, now time.Time, refreshTokenTime *time.Time, userHighestPossibleAAL AuthenticatorAssuranceLevel) SessionValidityReason {
	if s.NotAfter != nil && now.After(*s.NotAfter) {
		return SessionPastNotAfter
	}

	if config.Timebox != nil && *config.Timebox != 0 && now.After(s.CreatedAt.Add(*config.Timebox)) {
		return SessionPastTimebox
	}

	if config.InactivityTimeout != nil && *config.InactivityTimeout != 0 && now.After(s.LastRefreshedAt(refreshTokenTime).Add(*config.InactivityTimeout)) {
		return SessionTimedOut
	}

	if config.AllowLowAAL != nil && *config.AllowLowAAL != 0 && CompareAAL(ParseAAL(s.AAL), userHighestPossibleAAL) < 0 && now.After(s.CreatedAt.Add(*config.AllowLowAAL)) {
		return SessionLowAAL
	}

	return SessionValid
}

func (s *Session) DetermineTag(tags []string) string {
	if len(tags) == 0 {
		return ""
	}

	if s.Tag == nil {
		return tags[0]
	}

	tag := *s.Tag
	if tag == "" {
		return tags[0]
	}

	if slices.Contains(tags, tag) {
		return tag
	}

	return tags[0]
}

func NewSession(userID uuid.UUID, factorID *uuid.UUID) (*Session, error) {
	id := uuid.Must(uuid.NewV4())

	session := &Session{
		ID:       id,
		AAL:      AAL1.PointerString(),
		UserID:   userID,
		FactorID: factorID,
	}

	return session, nil
}

// LockSession waits for the session's row lock and holds it for the rest of the transaction.
func LockSession(tx *storage.Connection, id uuid.UUID) error {
	query := fmt.Sprintf("SELECT id FROM %q WHERE id = ? FOR UPDATE", Session{}.TableName())
	return errors.Wrap(tx.RawQuery(query, id).Exec(), "error locking session")
}

// FindSessionByID looks up a Session by the provided id. If forUpdate is set
// to true, then the SELECT statement used by the query has the form SELECT ...
// FOR UPDATE SKIP LOCKED. This means that a FOR UPDATE lock will only be
// acquired if there's no other lock. In case there is a lock, a
// IsNotFound(err) error will be retured.
func FindSessionByID(tx *storage.Connection, id uuid.UUID, forUpdate bool) (*Session, error) {
	session := &Session{}

	if forUpdate {
		// pop does not provide us with a way to execute FOR UPDATE
		// queries which lock the rows affected by the query from
		// being accessed by any other transaction that also uses FOR
		// UPDATE
		if err := tx.RawQuery(fmt.Sprintf("SELECT * FROM %q WHERE id = ? LIMIT 1 FOR UPDATE SKIP LOCKED;", session.TableName()), id).First(session); err != nil {
			if errors.Cause(err) == sql.ErrNoRows {
				return nil, SessionNotFoundError{}
			}

			return nil, err
		}
	}

	// once the rows are locked (if forUpdate was true), we can query again using pop
	if err := tx.Eager().Q().Where("id = ?", id).First(session); err != nil {
		if errors.Cause(err) == sql.ErrNoRows {
			return nil, SessionNotFoundError{}
		}
		return nil, errors.Wrap(err, "error finding session")
	}
	return session, nil
}

func FindSessionByUserID(tx *storage.Connection, userId uuid.UUID) (*Session, error) {
	session := &Session{}
	if err := tx.Eager().Q().Where("user_id = ?", userId).Order("created_at asc").First(session); err != nil {
		if errors.Cause(err) == sql.ErrNoRows {
			return nil, SessionNotFoundError{}
		}
		return nil, errors.Wrap(err, "error finding session")
	}
	return session, nil
}

func FindSessionsByFactorID(tx *storage.Connection, factorID uuid.UUID) ([]*Session, error) {
	sessions := []*Session{}
	if err := tx.Q().Where("factor_id = ?", factorID).All(&sessions); err != nil {
		return nil, err
	}
	return sessions, nil
}

// FindAllSessionsForUser finds all of the sessions for a user. If forUpdate is
// set, it will first lock on the user row which can be used to prevent issues
// with concurrency. If the lock is acquired, it will return a
// UserNotFoundError and the operation should be retried. If there are no
// sessions for the user, a nil result is returned without an error.
func FindAllSessionsForUser(tx *storage.Connection, userId uuid.UUID, forUpdate bool) ([]*Session, error) {
	if forUpdate {
		user := &User{}
		if err := tx.RawQuery(fmt.Sprintf("SELECT id FROM %q WHERE id = ? LIMIT 1 FOR UPDATE SKIP LOCKED;", user.TableName()), userId).First(user); err != nil {
			if errors.Cause(err) == sql.ErrNoRows {
				return nil, UserNotFoundError{}
			}

			return nil, err
		}
	}

	var sessions []*Session
	if err := tx.Where("user_id = ?", userId).All(&sessions); err != nil {
		if errors.Cause(err) == sql.ErrNoRows {
			return nil, nil
		}

		return nil, err
	}

	return sessions, nil
}

func updateFactorAssociatedSessions(tx *storage.Connection, userID, factorID uuid.UUID, aal string) error {
	return tx.RawQuery("UPDATE "+(&pop.Model{Value: Session{}}).TableName()+" set aal = ?, factor_id = ? WHERE user_id = ? AND factor_id = ?", aal, nil, userID, factorID).Exec()
}

// InvalidateSessionsWithAALLessThan ends the user's own sessions below level, those with no level
// recorded among them. An OAuth client's session cannot step up, and ends when its grant is revoked.
func InvalidateSessionsWithAALLessThan(tx *storage.Connection, userID uuid.UUID, level string) error {
	query := "DELETE FROM " + (&pop.Model{Value: Session{}}).TableName() +
		" WHERE user_id = ? AND (aal IS NULL OR aal < ?) AND oauth_client_id IS NULL"
	return tx.RawQuery(query, userID, level).Exec()
}

// Logout deletes all sessions for a user, with the sign-in codes that would open another and the
// identity links they started, and revokes their app MCP keys, which must not outlive a sign-out
// everywhere. The codes are locked first: one being redeemed is waited for, and the session it opened
// is deleted here.
func Logout(conn *storage.Connection, userId uuid.UUID) error {
	return conn.Transaction(func(tx *storage.Connection) error {
		if err := LockCodesInProgress(tx, userId); err != nil {
			return err
		}
		if err := lockUserOfSessions(tx, userId); err != nil {
			return err
		}
		if err := EndCodesInProgress(tx, userId); err != nil {
			return err
		}
		if err := tx.RawQuery("DELETE FROM "+(&pop.Model{Value: Session{}}).TableName()+" WHERE user_id = ?", userId).Exec(); err != nil {
			return err
		}
		return RevokeAllMCPAPIKeys(tx, userId)
	})
}

// lockUserOfSessions goes before a change to several of a user's sessions. Two such changes may reach
// the sessions in different orders, so they take turns on the user. A user already gone is no error.
func lockUserOfSessions(tx *storage.Connection, userID uuid.UUID) error {
	if _, err := LockUserAgainstChange(tx, userID); err != nil && !IsNotFoundError(err) {
		return err
	}
	return nil
}

// LogoutSession deletes the current session for a user
func LogoutSession(tx *storage.Connection, sessionId uuid.UUID) error {
	return tx.RawQuery("DELETE FROM "+(&pop.Model{Value: Session{}}).TableName()+" WHERE id = ?", sessionId).Exec()
}

// LogoutAllExceptMe deletes all sessions for a user except the current one
func LogoutAllExceptMe(conn *storage.Connection, sessionId uuid.UUID, userID uuid.UUID) error {
	return conn.Transaction(func(tx *storage.Connection) error {
		if err := lockUserOfSessions(tx, userID); err != nil {
			return err
		}
		return tx.RawQuery("DELETE FROM "+(&pop.Model{Value: Session{}}).TableName()+" WHERE id != ? AND user_id = ?", sessionId, userID).Exec()
	})
}

// RevokeOAuthSessions deletes all sessions associated with a specific OAuth client for a user
func RevokeOAuthSessions(tx *storage.Connection, userID uuid.UUID, oauthClientID uuid.UUID) error {
	return tx.RawQuery("DELETE FROM "+(&pop.Model{Value: Session{}}).TableName()+" WHERE user_id = ? AND oauth_client_id = ?", userID, oauthClientID).Exec()
}

func (s *Session) UpdateAALAndAssociatedFactor(tx *storage.Connection, aal AuthenticatorAssuranceLevel, factorID *uuid.UUID) error {
	s.FactorID = factorID
	aalAsString := aal.String()
	s.AAL = &aalAsString
	return tx.UpdateOnly(s, "aal", "factor_id")
}

func (s *Session) CalculateAALAndAMR(user *User) (aal AuthenticatorAssuranceLevel, amr []AMREntry, err error) {
	amr, aal = []AMREntry{}, AAL1
	for _, claim := range s.AMRClaims {
		if claim.IsAAL2Claim() {
			aal = AAL2
		}
		entry := AMREntry{Method: claim.GetAuthenticationMethod(), Timestamp: claim.UpdatedAt.Unix()}
		if entry.Method == SSOSAML.String() {
			// SSO users should only have one identity since they are excluded from account linking
			// These checks act as a safeguard in the event future changes break this assumption.
			identities := user.Identities
			if len(identities) == 1 {
				identity := identities[0]
				if identity.IsForSSOProvider() {
					entry.Provider = strings.TrimPrefix(identity.Provider, "sso:")
				}
			}
		}
		amr = append(amr, entry)

	}

	// makes sure that the AMR claims are always ordered most-recent first
	sort.Slice(amr, func(i, j int) bool {
		return amr[i].Timestamp > amr[j].Timestamp
	})

	return aal, amr, nil
}

func (s *Session) GetAAL() string {
	if s.AAL == nil {
		return ""
	}
	return *(s.AAL)
}

func (s *Session) IsAAL2() bool {
	return s.GetAAL() == AAL2.String()
}

// FindCurrentlyActiveRefreshToken returns the currently active refresh
// token in the session. This is the last created (ordered by the serial
// primary key) non-revoked refresh token for the session.
func (s *Session) FindCurrentlyActiveRefreshToken(tx *storage.Connection) (*RefreshToken, error) {
	var activeRefreshToken RefreshToken

	if err := tx.Q().Where("session_id = ? and revoked is false", s.ID).Order("id desc").First(&activeRefreshToken); err != nil {
		if errors.Cause(err) == sql.ErrNoRows || errors.Is(err, sql.ErrNoRows) {
			return nil, RefreshTokenNotFoundError{}
		}

		return nil, err
	}

	return &activeRefreshToken, nil
}

// GetScopeList returns the scopes as a slice
func (s *Session) GetScopeList() []string {
	if s.Scopes == nil {
		return []string{}
	}
	return ParseScopeString(*s.Scopes)
}

// HasScope checks if the session has a specific scope
func (s *Session) HasScope(scope string) bool {
	return HasScope(s.GetScopeList(), scope)
}

// FindActiveSessions finds every session that has not run out by now, most
// recently used first: what the admin API lists for Studio's Users view.
func FindActiveSessions(tx *storage.Connection, now time.Time) ([]*Session, error) {
	sessions := []*Session{}
	if err := tx.Q().Where("not_after IS NULL OR not_after > ?", now).Order("updated_at DESC").All(&sessions); err != nil {
		return nil, errors.Wrap(err, "error finding active sessions")
	}
	return sessions, nil
}

// FindActiveSessionsForUser is FindActiveSessions narrowed to one user's sessions, for the admin
// API's view of a single user.
func FindActiveSessionsForUser(tx *storage.Connection, userID uuid.UUID, now time.Time) ([]*Session, error) {
	sessions := []*Session{}
	q := tx.Q().Where("user_id = ? AND (not_after IS NULL OR not_after > ?)", userID, now)
	if err := q.Order("updated_at DESC").All(&sessions); err != nil {
		return nil, errors.Wrap(err, "error finding the user's active sessions")
	}
	return sessions, nil
}
