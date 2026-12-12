package erasure

import (
	"context"
	"encoding/json"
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
		subject, err := subjectAt(body, rule.EraseSubject)
		if err != nil {
			return err
		}
		_, err = e.Subject(ctx, tenant, subject)
		return err
	case rule.EraseTenant:
		_, err := e.Tenant(ctx, tenant, integration)
		return err
	case rule.RemoveConnection:
		return e.removeConnection(ctx, integration, tenant)
	}
	return fmt.Errorf("%w: the rule names no operation", ErrInvalid)
}

// subjectAt reads the subject from the event body as text. A string, or a whole number, is a
// subject; anything else, or a missing value, is not.
func subjectAt(body any, path string) (string, error) {
	v, ok := spec.Get(body, path)
	if !ok {
		return "", fmt.Errorf("%w: the event has no value at %q", ErrInvalid, path)
	}
	text, ok := subjectText(v)
	if !ok || text == "" {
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
		tag, err := tx.Exec(ctx, "UPDATE "+pgx.Identifier{store.Schema, "connections"}.Sanitize()+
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
