package store

import (
	"context"
	"encoding/json"
	"fmt"
)

// NewEvent is one verified inbound delivery, ready to be stored.
type NewEvent struct {
	Integration string
	EventID     string
	Topic       string
	Tenant      string
	// Headers holds only the id, topic and tenant headers and the definition's keepHeaders.
	Headers map[string]string
	// Body is the raw request body, already checked to be JSON.
	Body json.RawMessage
}

const insertEventSQL = `
insert into integrations.events (integration, event_id, topic, tenant, headers, body)
values ($1, $2, $3, $4, $5, $6)
on conflict (integration, event_id) do nothing`

// InsertEvent stores a delivery in state pending. It reports false, and stores nothing, when the
// delivery id was already stored for the integration.
func (s *Store) InsertEvent(ctx context.Context, ev NewEvent) (bool, error) {
	headers := ev.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	tag, err := s.pool.Exec(ctx, insertEventSQL,
		ev.Integration, ev.EventID, ev.Topic, ev.Tenant, headers, ev.Body)
	if err != nil {
		return false, fmt.Errorf("integrations store: insert event: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
