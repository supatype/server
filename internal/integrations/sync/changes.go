package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

// changesRow is one nightly pass for a tenant's model: it pages through the records the outside
// service says changed since the last pass, saves each through the version guard of Apply, and
// returns the latest update time it saw. That mark is stored when the pass ends, and is the next
// pass's {since}. A pass that fails stores no mark, so the next one starts from the same place.
func (r *Runner) changesRow(ctx context.Context, row store.SyncRow) (passResult, error) {
	src, lst, err := r.listing(row)
	if err != nil {
		return passResult{}, err
	}
	res := passResult{mark: row.Cursor}
	pages, err := r.walk(ctx, row, withSince(lst, row.Cursor), "", pageSink{
		take: func(ctx context.Context, page graphPage) error {
			if err := r.savePage(ctx, row, src, page.items); err != nil {
				return err
			}
			res.rows += len(page.items)
			res.mark = highWater(res.mark, page.items, src.Changes.Cursor)
			return nil
		},
		advance: func(ctx context.Context, _ string) error { return r.cfg.Phases.TouchSync(ctx, row.SyncKey) },
	})
	res.pages = pages
	return res, err
}

// withSince copies a listing with {since} filled in the request's path and in each variable that is a
// string. The manifest's own listing is shared and never changes. The value is escaped for the path
// and written as is into a JSON string.
func withSince(lst *spec.Listing, since string) *spec.Listing {
	out := *lst
	req := lst.Request
	req.Path = strings.ReplaceAll(req.Path, "{"+spec.VarSince+"}", url.QueryEscape(since))
	req.Variables = make(map[string]json.RawMessage, len(lst.Request.Variables))
	for name, raw := range lst.Request.Variables {
		req.Variables[name] = fillSince(raw, since)
	}
	out.Request = req
	return &out
}

func fillSince(raw json.RawMessage, since string) json.RawMessage {
	var text string
	token := "{" + spec.VarSince + "}"
	if json.Unmarshal(raw, &text) != nil || !strings.Contains(text, token) {
		return raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// A filter such as "updated_at:>{since}" must reach the service as written, so no HTML escaping.
	enc.SetEscapeHTML(false)
	_ = enc.Encode(strings.ReplaceAll(text, token, since)) // a string always encodes
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// highWater is the latest of mark and the update times the records carry at path.
func highWater(mark string, items []any, path string) string {
	for _, item := range items {
		v, ok := spec.Get(item, path)
		if !ok || v == nil {
			continue
		}
		if at := rowText(scalar(v)); later(at, mark) {
			mark = at
		}
	}
	return mark
}

// later compares two update times as times when both read as RFC 3339, and as text otherwise.
func later(a, b string) bool {
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA == nil && errB == nil {
		return ta.After(tb)
	}
	return a > b
}
