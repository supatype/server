package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// HandleTopic runs one erasure topic of an integration definition. The caller (the event processor)
// has already worked out the tenant from the verified event and passes the decoded event body.
//
// Nothing here fetches the object from the outside service: an erasure topic names who to erase,
// and what to erase comes from the manifest. That is deliberate. A removal or an erasure arrives for
// something that no longer exists on the other side, so there is nothing to fetch.
//
//   - eraseSubject reads the subject from the body at the rule's path and calls Subject.
//   - eraseTenant calls Tenant for the integration.
//   - removeConnection marks the stored connection removed and clears both sealed keys. The data is
//     kept until the tenant erase.
//
// An error is returned for an event the rule cannot be applied to (no subject at the path, no tenant),
// wrapping ErrInvalid, so the processor can tell it from a database failure.
func (e *Eraser) HandleTopic(ctx context.Context, integration string, rule spec.ErasureRule, tenant string, body any) error {
	switch {
	case rule.EraseSubject != "":
		return e.eraseSubject(ctx, rule, tenant, body)
	case rule.EraseTenant:
		_, err := e.Tenant(ctx, tenant, integration)
		return err
	case rule.RemoveConnection:
		return e.removeConnection(ctx, integration, tenant)
	}
	return fmt.Errorf("%w: the rule names no operation", ErrInvalid)
}

// eraseSubject blanks the personal columns of the subject the body names at the rule's path. When
// that value is missing or empty and the rule names a fallback path, it blanks by the models'
// subjectFallback column instead, using the value at the fallback path. A value that is there but
// not usable (a fraction, an object) is refused, not replaced by the fallback.
func (e *Eraser) eraseSubject(ctx context.Context, rule spec.ErasureRule, tenant string, body any) error {
	subject, err := subjectAt(body, rule.EraseSubject)
	if err == nil {
		_, err = e.Subject(ctx, tenant, subject)
		return err
	}
	if rule.EraseSubjectFallback == "" || !errors.Is(err, errNoSubject) {
		return err
	}
	value, ferr := subjectAt(body, rule.EraseSubjectFallback)
	if ferr != nil {
		return fmt.Errorf("%w: the event has no subject at %q and no usable fallback at %q",
			ErrInvalid, rule.EraseSubject, rule.EraseSubjectFallback)
	}
	_, err = e.SubjectFallback(ctx, tenant, value)
	return err
}

// errNoSubject marks a value that is missing or empty, as opposed to one that is not usable.
var errNoSubject = errors.New("no subject")

// subjectAt reads the subject from the event body as text. A string, or a whole number, is a
// subject; anything else, or a missing value, is not. A missing or empty value also wraps
// errNoSubject.
func subjectAt(body any, path string) (string, error) {
	v, ok := spec.Get(body, path)
	if !ok {
		return "", fmt.Errorf("%w: the event has no value at %q: %w", ErrInvalid, path, errNoSubject)
	}
	text, ok := subjectText(v)
	if text == "" && ok {
		return "", fmt.Errorf("%w: the value at %q is empty: %w", ErrInvalid, path, errNoSubject)
	}
	if !ok {
		return "", fmt.Errorf("%w: the value at %q is not a usable subject", ErrInvalid, path)
	}
	return text, nil
}

func subjectText(v any) (string, bool) {
	switch n := v.(type) {
	case string:
		return n, true
	case json.Number:
		return n.String(), true
	case int:
		return strconv.Itoa(n), true
	case int64:
		return strconv.FormatInt(n, 10), true
	case float64:
		if n != float64(int64(n)) {
			return "", false
		}
		return strconv.FormatInt(int64(n), 10), true
	}
	return "", false
}

// removeConnection marks the tenant's connection removed and clears the sealed key and renewal
// secret. It is a no-op when the table, the row or the removal already exists.
func (e *Eraser) removeConnection(ctx context.Context, integration, tenant string) error {
	if e.db == nil {
		return ErrUnavailable
	}
	n, err := e.inTx(ctx, func(tx pgx.Tx) (int64, error) {
		ok, err := tableExists(ctx, tx, "connections")
		if err != nil || !ok {
			return 0, err
		}
		tag, err := tx.Exec(ctx, "UPDATE "+qualify(store.Schema, "connections")+
			" SET state = 'removed', key_sealed = NULL, key_expires_at = NULL, renewal_sealed = NULL,"+
			" renewal_expires_at = NULL, key_id = NULL, updated_at = now()"+
			" WHERE integration = $1 AND tenant = $2 AND state <> 'removed'", integration, tenant)
		if err != nil {
			return 0, fmt.Errorf("remove connection: %w", err)
		}
		return tag.RowsAffected(), nil
	})
	if err != nil {
		return fmt.Errorf("erasure: %w", err)
	}
	e.log.WithField("op", "remove_connection").WithField("connections", n).Info("erasure done")
	return nil
}
