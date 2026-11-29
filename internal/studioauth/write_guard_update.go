package studioauth

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/supatype/server/internal/studiobootstrap"
	"github.com/supatype/server/internal/studioctx"
)

// unchanged reports whether an update body leaves every protected column as it is stored. It
// refuses, naming the columns, when any row the update would touch holds a different value, and
// it refuses when the stored rows cannot be read: a write it could not check does not go through.
func (g writeGuard) unchanged(body []byte, table string, prot studiobootstrap.TableProtection, filter url.Values, profile string) bool {
	var patch map[string]json.RawMessage
	if err := json.Unmarshal(body, &patch); err != nil || patch == nil {
		return g.refuse(http.StatusBadRequest, "an update body must be a JSON object")
	}
	sent := presentColumns(protectedColumns(prot), patch)
	if len(sent) == 0 {
		return true
	}
	rows, ok := g.storedRows(table, filter, sent, profile)
	if !ok {
		return false
	}
	changed := changedColumns(rows, patch, sent)
	if len(changed) == 0 {
		return true
	}
	return g.refuse(http.StatusBadRequest, "Studio cannot change "+strings.Join(changed, ", ")+" on \""+table+
		"\": it is set by the database or by who created the record")
}

// rawText is a JSON scalar as filter text: a string without its quotes, anything else as written.
func rawText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(bytes.TrimSpace(raw))
}

func presentColumns(protected []string, patch map[string]json.RawMessage) []string {
	var sent []string
	for _, column := range protected {
		if _, ok := patch[column]; ok {
			sent = append(sent, column)
		}
	}
	return sent
}

func changedColumns(rows []map[string]json.RawMessage, patch map[string]json.RawMessage, sent []string) []string {
	var changed []string
	for _, column := range sent {
		for _, row := range rows {
			if !sameValue(row[column], patch[column]) {
				changed = append(changed, column)
				break
			}
		}
	}
	return changed
}

// storedRows reads the named columns of the rows `filter` selects, through the router as the
// service role: this read exists to check a write, so it must see every row the write would.
// It reports false, having written the response, when the read fails or the answer is cut short
// by a row cap, since an unchecked row could carry the change.
func (g writeGuard) storedRows(table string, filter url.Values, columns []string, profile string) ([]map[string]json.RawMessage, bool) {
	key := strings.TrimSpace(g.c.ServiceRoleKey)
	if key == "" {
		return nil, g.refuse(http.StatusServiceUnavailable, "service role key not configured, so Studio writes cannot be checked")
	}
	rec := httptest.NewRecorder()
	g.inner.ServeHTTP(rec, g.readRequest(table, filter, columns, key, profile))
	if rec.Code != http.StatusOK && rec.Code != http.StatusPartialContent {
		return nil, g.refuse(http.StatusServiceUnavailable, "could not read the stored record to check this write")
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || cutShort(rec.Header(), len(rows)) {
		return nil, g.refuse(http.StatusServiceUnavailable, "could not read every record this write touches, so it cannot be checked")
	}
	return rows, true
}

// readRequest is a GET of the protected columns of the rows the write selects, in the schema
// `profile` names, or the default one when empty. It is a copy of
// the write request, so a tenant is resolved from the same host, and it routes on its own path.
func (g writeGuard) readRequest(table string, filter url.Values, columns []string, serviceKey, profile string) *http.Request {
	query := url.Values{}
	for name, values := range filter {
		if name != "select" && name != "columns" {
			query[name] = slices.Clone(values)
		}
	}
	query.Set("select", strings.Join(quotedColumns(columns), ","))
	path := "/rest/v1/" + table
	route := chi.NewRouteContext()
	route.RoutePath = path
	ctx := context.WithValue(studioctx.WithProxied(g.req.Context()), chi.RouteCtxKey, route)
	read := g.req.Clone(ctx)
	read.Method = http.MethodGet
	read.URL.Path, read.URL.RawPath, read.URL.RawQuery = path, "", query.Encode()
	read.Body, read.ContentLength = http.NoBody, 0
	for _, name := range []string{"Content-Type", "Content-Length", "Prefer", "Range", "If-Match", "If-None-Match"} {
		read.Header.Del(name)
	}
	read.Header.Del("Content-Profile")
	read.Header.Del("Accept-Profile")
	if profile != "" {
		read.Header.Set("Accept-Profile", profile)
	}
	read.Header.Set("Accept", "application/json")
	read.Header.Set("Prefer", "count=exact")
	read.Header.Set("Authorization", "Bearer "+serviceKey)
	read.Header.Set("apikey", serviceKey)
	return read
}

var plainColumn = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// quotedColumns double-quotes the names PostgREST would otherwise fold or split.
func quotedColumns(columns []string) []string {
	out := make([]string, len(columns))
	for i, column := range columns {
		out[i] = column
		if !plainColumn.MatchString(column) {
			out[i] = `"` + strings.ReplaceAll(column, `"`, `\"`) + `"`
		}
	}
	return out
}

// cutShort reports whether the answer cannot be shown to hold every row the write touches: it
// states no total, or a total above the rows it holds, which is what a server row cap does to a
// read that a write does not obey.
func cutShort(h http.Header, got int) bool {
	_, total, ok := strings.Cut(h.Get("Content-Range"), "/")
	if !ok {
		return true
	}
	n, err := strconv.Atoi(total)
	return err != nil || n != got
}

var uuidText = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// timeLayouts are the spellings of an instant Postgres and a browser produce between them.
var timeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999-07",
	"2006-01-02T15:04:05.999999999-0700",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999-07",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02",
}

// sameValue reports whether a stored JSON value and a sent one are the same value, so a save
// that sends back what it loaded is not a change. Ids compare without case and instants to the
// second, since a client may drop sub-second precision or re-spell the offset.
func sameValue(stored, sent json.RawMessage) bool {
	var a, b any
	if json.Unmarshal(stored, &a) != nil || json.Unmarshal(sent, &b) != nil {
		return false
	}
	as, aIsString := a.(string)
	bs, bIsString := b.(string)
	if aIsString && bIsString {
		return as == bs || sameID(as, bs) || sameInstant(as, bs)
	}
	return bytes.Equal(mustMarshal(a), mustMarshal(b))
}

func sameID(a, b string) bool {
	return uuidText.MatchString(a) && uuidText.MatchString(b) && strings.EqualFold(a, b)
}

func sameInstant(a, b string) bool {
	ta, okA := parseInstant(a)
	tb, okB := parseInstant(b)
	return okA && okB && ta.Truncate(time.Second).Equal(tb.Truncate(time.Second))
}

func parseInstant(s string) (time.Time, bool) {
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
