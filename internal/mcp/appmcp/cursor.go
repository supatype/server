package appmcp

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/pgrstlogic"
)

// The keyset cursor of _list (contract section 8.3). It holds the last row's order value and key,
// the direction, and a hash of the order and filter, signed with a key derived from the tenant's
// gateway key, so a client cannot forge one or replay it under other arguments, for another user or
// after it expires.
const (
	cursorVersion = 1
	cursorTTL     = 15 * time.Minute
	cursorLabel   = "app-mcp-cursor/v1"

	asc  = "asc"
	desc = "desc"

	restart = "start again without cursor"
)

// cursorPayload is what a cursor signs. LV is the last row's value of the order field, LK its key
// columns.
type cursorPayload struct {
	V   int                        `json:"v"`
	T   string                     `json:"t"`
	Sub string                     `json:"sub"`
	CID string                     `json:"cid"`
	Exp int64                      `json:"exp"`
	O   string                     `json:"o"`
	D   string                     `json:"d"`
	H   string                     `json:"h"`
	LV  json.RawMessage            `json:"lv"`
	LK  map[string]json.RawMessage `json:"lk"`
}

// cursorKey is the key cursors are signed with: the tenant's gateway key, run through the label so
// the gateway key itself never signs anything else.
func cursorKey(ts toolSet, c mcpserver.Caller) ([]byte, error) {
	if ts.keys == nil {
		return nil, errors.New("cursor paging is not available: no gateway key is configured")
	}
	key := ts.keys.KeyFor(string(c.Tenant))
	if key == "" {
		return nil, errors.New("cursor paging is not available: no gateway key for this project")
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(cursorLabel)) //nolint:errcheck // hash writes never fail
	return mac.Sum(nil), nil
}

func sign(key, payload []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(payload) //nolint:errcheck // hash writes never fail
	return mac.Sum(nil)
}

// issue signs a cursor.
func issue(key []byte, p cursorPayload) string {
	// cursorPayload holds only strings, numbers and raw JSON that was valid when it was read.
	body, _ := json.Marshal(p)
	enc := base64.RawURLEncoding
	return enc.EncodeToString(body) + "." + enc.EncodeToString(sign(key, body))
}

// open checks a cursor's signature and reads its payload. A cursor that was altered, or was not
// issued by this service, is refused alike.
func open(key []byte, token string) (cursorPayload, error) {
	var p cursorPayload
	bad := errors.New("this cursor is not valid: it was altered or was not issued by this server; " + restart)
	body64, sig64, found := strings.Cut(token, ".")
	if !found {
		return p, bad
	}
	enc := base64.RawURLEncoding
	body, errBody := enc.DecodeString(body64)
	sig, errSig := enc.DecodeString(sig64)
	if errBody != nil || errSig != nil || !hmac.Equal(sig, sign(key, body)) {
		return p, bad
	}
	if err := json.Unmarshal(body, &p); err != nil || p.V != cursorVersion {
		return p, bad
	}
	return p, nil
}

// listOrder is the order a list is walked in. Implicit says the caller named none, so the key
// ascending was used and the answer says so.
type listOrder struct {
	field    string
	dir      string
	implicit bool
}

func (o listOrder) String() string { return o.field + "." + o.dir }

// resolveOrder reads the caller's order, which BuildListQuery has already checked, or falls back
// to the first key column ascending. ok is false for a model with no key, which cannot be paged.
func resolveOrder(m Model, order string) (listOrder, bool) {
	if order == "" {
		if len(m.Key) == 0 {
			return listOrder{}, false
		}
		return listOrder{field: m.Key[0], dir: asc, implicit: true}, true
	}
	field, dir, found := strings.Cut(order, ".")
	if !found {
		dir = asc
	}
	return listOrder{field: field, dir: dir}, len(m.Key) > 0
}

// sortColumns are the columns a list is ordered by: the order field, then each key column, so rows
// with equal order values always come in the same sequence.
func sortColumns(m Model, o listOrder) []string {
	cols := []string{o.field}
	for _, k := range m.Key {
		if k != o.field {
			cols = append(cols, k)
		}
	}
	return cols
}

// orderParam is the PostgREST order the list is fetched with. Nulls come last in both directions,
// which is what the next page's filter assumes.
func orderParam(m Model, o listOrder) string {
	cols := sortColumns(m, o)
	parts := make([]string, len(cols))
	for i, col := range cols {
		parts[i] = col + "." + o.dir
		if i == 0 {
			parts[i] += ".nullslast"
		}
	}
	return strings.Join(parts, ",")
}

// filterHash is the hash of the model, order and filter a cursor is valid for. Limit is left out, so a
// walk can change its page size. The model and its table are in it so a cursor from one model is
// refused on another.
func filterHash(m Model, o listOrder, filter map[string]string) string {
	if filter == nil {
		filter = map[string]string{}
	}
	// A map of strings sorts its keys when encoded, so the encoding is canonical.
	canon, _ := json.Marshal(struct {
		M string            `json:"m"`
		S string            `json:"s"`
		T string            `json:"t"`
		O string            `json:"o"`
		D string            `json:"d"`
		F map[string]string `json:"f"`
	}{m.Model, m.Schema, m.Table, o.field, o.dir, filter})
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}

// listPlan is how one _list call is paged: its order, the filters a cursor adds, and the key that
// signs the cursor it answers with.
type listPlan struct {
	m      Model
	order  listOrder
	limit  int
	paged  bool
	hash   string
	extra  url.Values
	resume bool
}

// planList checks the cursor against this call and works out the extra query parameters. A call
// with offset keeps offset paging: no cursor in, none out.
func planList(ts toolSet, c mcpserver.Caller, m Model, in listArgs, q url.Values) (listPlan, error) {
	if in.cursor != "" && in.offset != nil {
		return listPlan{}, errors.New("cursor and offset cannot be used together: use cursor to continue a list, or offset to skip records")
	}
	order, ok := resolveOrder(m, in.order)
	plan := listPlan{m: m, order: order, paged: ok && in.offset == nil, extra: url.Values{}}
	plan.limit, _ = strconv.Atoi(q.Get("limit"))
	if !ok || (in.cursor == "" && in.offset != nil) {
		return plan, nil
	}
	plan.hash = filterHash(m, order, in.filter)
	if in.cursor == "" {
		return plan, nil
	}
	after, err := verifyCursor(ts, c, plan, in.cursor)
	if err != nil {
		return plan, err
	}
	extra, err := pageAfter(m, order, after)
	plan.extra, plan.resume = extra, true
	return plan, err
}

// verifyCursor refuses a cursor that is not this caller's, for this list, or has run out.
func verifyCursor(ts toolSet, c mcpserver.Caller, plan listPlan, token string) (cursorPayload, error) {
	key, err := cursorKey(ts, c)
	if err != nil {
		return cursorPayload{}, err
	}
	p, err := open(key, token)
	if err != nil {
		return p, err
	}
	if ts.clock().Unix() >= p.Exp {
		return p, errors.New("this cursor has expired (a cursor lasts 15 minutes); " + restart)
	}
	if p.T != string(c.Tenant) || p.Sub != c.Sub || p.CID != c.ClientID {
		return p, errors.New("this cursor was issued to a different user, client or project; " + restart)
	}
	if p.H != plan.hash || p.O != plan.order.field || p.D != plan.order.dir {
		return p, errors.New("this cursor was issued for a different order or filter; " + restart)
	}
	return p, nil
}

// apply sets the order and the page size on the query, and adds what continues after the cursor.
// One more record than asked for is fetched, to know whether another page exists.
func (p listPlan) apply(q url.Values) {
	if p.order.field == "" {
		return
	}
	// An offset walk with an order of its own is sent as it always was.
	if p.paged || p.order.implicit {
		q.Set("order", orderParam(p.m, p.order))
	}
	if p.paged {
		q.Set("limit", strconv.Itoa(p.limit+1))
	}
	for name, values := range p.extra {
		for _, v := range values {
			q.Add(name, v)
		}
	}
}

// errBadCursor is what a cursor whose contents do not fit this list says. A cursor that passed its
// signature can only fail this when the model changed since it was issued.
var errBadCursor = errors.New("this cursor is not valid: it does not fit this model; " + restart)

// pageAfter is the filter for the records after a cursor's row: the tuple compare of the sort
// columns, written as PostgREST logic. Nulls sort last, so a row whose order value is not null is
// followed by every row with a null one, and a null one only by rows with a null and a larger key.
func pageAfter(m Model, o listOrder, p cursorPayload) (url.Values, error) {
	op := "gt"
	if o.dir == desc {
		op = "lt"
	}
	values := map[string]string{}
	for _, k := range m.Key {
		text, ok := scalarText(p.LK[k])
		if !ok {
			return nil, errBadCursor
		}
		values[k] = text
	}
	q, cols, tail := url.Values{}, sortColumns(m, o), []string(nil)
	switch nullable := !m.IsKey(o.field); {
	case nullable && isNull(p.LV):
		q.Set(o.field, "is.null")
		cols = cols[1:]
	default:
		text, ok := scalarText(p.LV)
		if !ok {
			return nil, errBadCursor
		}
		values[o.field] = text
		if nullable {
			tail = []string{pgrstlogic.IsNull(o.field)}
		}
	}
	if len(tail) == 0 && len(cols) == 1 {
		q.Add(cols[0], op+"."+values[cols[0]])
		return q, nil
	}
	q.Add("or", pgrstlogic.Group(append(tupleAfter(cols, values, op), tail...)...))
	return q, nil
}

// tupleAfter is one term per column: that column past its value with every column before it equal.
func tupleAfter(cols []string, values map[string]string, op string) []string {
	terms := make([]string, 0, len(cols))
	for i, col := range cols {
		step := pgrstlogic.Cond(col, op, values[col])
		if i == 0 {
			terms = append(terms, step)
			continue
		}
		parts := make([]string, 0, i+1)
		for _, before := range cols[:i] {
			parts = append(parts, pgrstlogic.Cond(before, "eq", values[before]))
		}
		terms = append(terms, pgrstlogic.And(append(parts, step)...))
	}
	return terms
}

func isNull(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || string(t) == "null"
}

// scalarText is the text a filter compares a JSON string, number or boolean with. Null, objects and
// arrays have none.
func scalarText(raw json.RawMessage) (string, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return "", false
	}
	switch t[0] {
	case '"':
		var s string
		return s, json.Unmarshal(t, &s) == nil
	case 't', 'f', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return string(t), true
	}
	return "", false
}

// nextCursor signs the cursor that continues after row, the last record of a page. When this list
// cannot be paged by cursor it returns why instead, so the answer can tell the agent to use offset.
func (p listPlan) nextCursor(ts toolSet, c mcpserver.Caller, row json.RawMessage) (cursor, why string, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(row, &fields); err != nil {
		return "", "", fmt.Errorf("the gateway's record was not an object: %w", err)
	}
	if why := p.unpageable(fields); why != "" {
		return "", why, nil
	}
	key, err := cursorKey(ts, c)
	if err != nil {
		return "", "", err
	}
	payload := cursorPayload{
		V: cursorVersion, T: string(c.Tenant), Sub: c.Sub, CID: c.ClientID, Exp: ts.clock().Add(cursorTTL).Unix(),
		O: p.order.field, D: p.order.dir, H: p.hash, LV: fields[p.order.field], LK: map[string]json.RawMessage{},
	}
	for _, k := range p.m.Key {
		payload.LK[k] = fields[k]
	}
	return issue(key, payload), "", nil
}

// unpageable says why the list cannot be continued by cursor from this last row, or is empty when it
// can. A field with a read rule can come back null whatever it holds, so a cursor could not tell where
// it was, and a value that is not a plain scalar has no filter that compares it.
func (p listPlan) unpageable(last map[string]json.RawMessage) string {
	for _, col := range sortColumns(p.m, p.order) {
		if f, ok := p.m.Field(col); !ok || !f.Readable {
			return col + " is not a field this connection can always read"
		}
		_, plain := scalarText(last[col])
		if !plain && !(col == p.order.field && !p.m.IsKey(col) && isNull(last[col])) {
			return col + " holds a value with no plain text form (null, an object or a list)"
		}
	}
	return ""
}

// answer is the _list answer: the records, the total on the first page, the order when the caller
// named none, and nextCursor when the call did not use offset. Records are cut to the size cap first,
// so the cursor is minted from the last record actually returned (contract section 8.2).
func (p listPlan) answer(ts toolSet, c mcpserver.Caller, resp mcpserver.UpstreamResponse) (map[string]any, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(resp.Body, &rows); err != nil {
		return nil, errors.New("the gateway's answer was not a list of rows")
	}
	more := p.paged && len(rows) > p.limit
	if more {
		rows = rows[:p.limit]
	}
	out := map[string]any{}
	// After the first page the total would count only what is left, so it is not given.
	if total := mcpserver.ParseTotal(resp.Header); total != nil && !p.resume {
		out["count"] = *total
	}
	if p.order.implicit {
		out["order"] = p.order.String()
	}
	// The rows came out of json.Unmarshal, so they are JSON and fitRecords cannot refuse them.
	_ = fitRecords(out, rows)
	if !p.paged {
		return out, nil
	}
	out["nextCursor"] = nil
	if !more && out["truncated"] == nil {
		return out, nil
	}
	return out, p.addCursor(ts, c, out)
}

// addCursor sets nextCursor from the last record kept in out. A cursor is long, so when it pushes the
// answer over the cap one more record is dropped and the cursor minted again from the new last record.
// When no cursor can be given the note says why, after the truncation sentence when there is one.
func (p listPlan) addCursor(ts toolSet, c mcpserver.Caller, out map[string]any) error {
	kept, _ := out["records"].([]json.RawMessage)
	for len(kept) > 0 {
		cursor, why, err := p.nextCursor(ts, c, kept[len(kept)-1])
		if err != nil {
			return err
		}
		if why != "" {
			addNote(out, "More records exist, but this list cannot be continued with a cursor because "+why+". Use offset to page.")
			return nil
		}
		out["nextCursor"] = cursor
		if envelopeSize(out, len(kept), recordBytes(kept)) <= maxOutputBytes {
			return nil
		}
		kept = kept[:len(kept)-1]
		out["records"], out["truncated"] = kept, true
		addNote(out, truncatedNote)
	}
	out["nextCursor"] = nil
	addNote(out, "More records exist, but this list cannot be continued with a cursor because no record fits in the answer. Use offset to page.")
	return nil
}
