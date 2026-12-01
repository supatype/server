package appmcp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/mcp/mcpserver"
	"github.com/supatype/server/internal/pgrstlogic"
)

// memTable is a table behind a fake PostgREST: it answers a list call the way PostgREST does, by
// the filters, the `or` logic tree, the order (nulls last as asked) and the limit of the query. A
// logic tree the gateway's checker would refuse fails the test, so what the tool sends is proved to
// be what the gateway admits.
type memTable struct {
	t     *testing.T
	kinds map[string]string // column -> "text" or "int"
	rows  []map[string]json.RawMessage
	// queries are the data calls it answered.
	queries []url.Values
}

func (tb *memTable) Do(_ context.Context, req mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
	u, err := url.Parse(req.Path)
	if err != nil {
		tb.t.Fatal(err)
	}
	q := u.Query()
	tb.queries = append(tb.queries, q)
	out := slices.Clone(tb.rows)
	for name, values := range q {
		for _, v := range values {
			if name == "or" {
				if off, ok := pgrstlogic.Check(v, func(c string) bool { _, ok := tb.kinds[c]; return ok }); !ok {
					tb.t.Errorf("the gateway would refuse or=%s at %q", v, off)
				}
				pred := tb.parseGroup(v)
				out = slices.DeleteFunc(out, func(r map[string]json.RawMessage) bool { return !pred(r) })
			} else if tb.kinds[name] != "" {
				op, lit, _ := strings.Cut(v, ".")
				out = slices.DeleteFunc(out, func(r map[string]json.RawMessage) bool { return !tb.compare(r, name, op, lit) })
			}
		}
	}
	tb.sortBy(out, q.Get("order"))
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && len(out) > n {
		out = out[:n]
	}
	body, _ := json.Marshal(out)
	return mcpserver.UpstreamResponse{Status: 200, Body: body}, nil
}

func (tb *memTable) text(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// cmp compares two cells of a column. Callers handle nulls first.
func (tb *memTable) cmp(col string, a, b string) int {
	if tb.kinds[col] == "int" {
		x, _ := strconv.Atoi(a)
		y, _ := strconv.Atoi(b)
		return x - y
	}
	return strings.Compare(a, b)
}

func (tb *memTable) compare(r map[string]json.RawMessage, col, op, lit string) bool {
	cell := string(r[col])
	if op == "is" {
		return lit == "null" && cell == "null"
	}
	if cell == "null" {
		return false
	}
	c := tb.cmp(col, tb.text(r[col]), lit)
	switch op {
	case "eq":
		return c == 0
	case "gt":
		return c > 0
	case "lt":
		return c < 0
	case "gte":
		return c >= 0
	}
	tb.t.Fatalf("operator %s is not simulated", op)
	return false
}

func (tb *memTable) sortBy(rows []map[string]json.RawMessage, order string) {
	type key struct {
		col  string
		desc bool
	}
	var keys []key
	for _, part := range strings.Split(order, ",") {
		bits := strings.Split(part, ".")
		keys = append(keys, key{bits[0], len(bits) > 1 && bits[1] == "desc"})
		if len(bits) > 2 && bits[2] != "nullslast" {
			tb.t.Fatalf("order %q: only nullslast is simulated", part)
		}
	}
	slices.SortStableFunc(rows, func(a, b map[string]json.RawMessage) int {
		for _, k := range keys {
			an, bn := string(a[k.col]) == "null", string(b[k.col]) == "null"
			if an || bn {
				if an != bn {
					if an {
						return 1
					}
					return -1
				}
				continue
			}
			if c := tb.cmp(k.col, tb.text(a[k.col]), tb.text(b[k.col])); c != 0 {
				if k.desc {
					return -c
				}
				return c
			}
		}
		return 0
	})
}

// A tiny evaluator of the logic trees the tool writes: groups, and(...), or(...) and
// column.op.value with a quoted or bare value.
func (tb *memTable) parseGroup(s string) func(map[string]json.RawMessage) bool {
	p := &evalParser{tb: tb, s: s}
	f := p.group(false)
	if p.i != len(s) {
		tb.t.Fatalf("trailing text in %q", s)
	}
	return f
}

type evalParser struct {
	tb *memTable
	s  string
	i  int
}

func (p *evalParser) group(conj bool) func(map[string]json.RawMessage) bool {
	p.i++ // (
	var items []func(map[string]json.RawMessage) bool
	for {
		items = append(items, p.item())
		if p.s[p.i] == ',' {
			p.i++
			continue
		}
		p.i++ // )
		break
	}
	return func(r map[string]json.RawMessage) bool {
		for _, it := range items {
			if it(r) != conj {
				return !conj
			}
		}
		return conj
	}
}

func (p *evalParser) item() func(map[string]json.RawMessage) bool {
	if strings.HasPrefix(p.s[p.i:], "and(") {
		p.i += 3
		return p.group(true)
	}
	if strings.HasPrefix(p.s[p.i:], "or(") {
		p.i += 2
		return p.group(false)
	}
	col := p.upTo('.')
	op := p.upTo('.')
	var lit string
	if p.s[p.i] == '"' {
		p.i++
		var b strings.Builder
		for p.s[p.i] != '"' {
			if p.s[p.i] == '\\' {
				p.i++
			}
			b.WriteByte(p.s[p.i])
			p.i++
		}
		p.i++
		lit = b.String()
	} else {
		start := p.i
		for p.s[p.i] != ',' && p.s[p.i] != ')' {
			p.i++
		}
		lit = p.s[start:p.i]
	}
	return func(r map[string]json.RawMessage) bool { return p.tb.compare(r, col, op, lit) }
}

func (p *evalParser) upTo(c byte) string {
	start := p.i
	for p.s[p.i] != c {
		p.i++
	}
	p.i++
	return p.s[start : p.i-1]
}

func newTable(t *testing.T, kinds map[string]string) *memTable {
	return &memTable{t: t, kinds: kinds}
}

func cellOf(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// add inserts a row from column values: a string, an int, or nil for null.
func (tb *memTable) add(cols map[string]any) {
	row := map[string]json.RawMessage{}
	for c, v := range cols {
		row[c] = cellOf(v)
	}
	tb.rows = append(tb.rows, row)
}

func (tb *memTable) remove(id string) {
	tb.rows = slices.DeleteFunc(tb.rows, func(r map[string]json.RawMessage) bool { return tb.text(r["id"]) == id })
}

type listCall struct {
	Filter map[string]string `json:"filter,omitempty"`
	Order  string            `json:"order,omitempty"`
	Limit  int               `json:"limit,omitempty"`
	Offset *int              `json:"offset,omitempty"`
	Cursor string            `json:"cursor,omitempty"`
}

// cursorTools is a tool set over up with a gateway key and a clock the test moves.
func cursorTools(up mcpserver.Upstream) (toolSet, *time.Time) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	ts := toolsOver(up)
	ts.keys = mcpserver.FixedGatewayKey("gateway-key-of-proj1")
	ts.clock = func() time.Time { return now }
	return ts, &now
}

func listAs(ts toolSet, c mcpserver.Caller, m Model, lc listCall) (map[string]any, error) {
	body, _ := json.Marshal(lc)
	a, err := parseArgs(body)
	if err != nil {
		return nil, err
	}
	out, err := runList(context.Background(), ts, c, m, a)
	if err != nil {
		return nil, err
	}
	return out.(map[string]any), nil
}

func idsOf(t *testing.T, out map[string]any, col string) []string {
	t.Helper()
	var ids []string
	for _, raw := range out["records"].([]json.RawMessage) {
		var row map[string]json.RawMessage
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		var s string
		if json.Unmarshal(row[col], &s) != nil {
			s = string(row[col])
		}
		ids = append(ids, s)
	}
	return ids
}

func nextOf(out map[string]any) string {
	s, _ := out["nextCursor"].(string)
	return s
}

func taskKinds() map[string]string {
	return map[string]string{"id": "text", "title": "text", "status": "text", "points": "int"}
}

func pointsOf(i int, points ...any) any { return points[i%len(points)] }

func seedTasks(tb *memTable, n int) {
	for i := range n {
		tb.add(map[string]any{
			"id": fmt.Sprintf("t%03d", i), "title": fmt.Sprintf("task %d", i), "status": []string{"open", "done"}[i%2],
			"points": pointsOf(i, 1, 2, 3, nil, 2),
		})
	}
}

// walkCase is one way of walking the whole table.
type walkCase struct {
	name string
	call listCall
}

// A walk of a list whose order values repeat, with rows deleted and inserted between pages, shows
// each row that was there throughout exactly once and no row twice.
func TestAWalkWithChangesBetweenPagesRepeatsNothingAndSkipsNothing(t *testing.T) {
	cases := []walkCase{
		{"default order", listCall{Limit: 4}},
		{"ascending, duplicates and nulls", listCall{Order: "points.asc", Limit: 4}},
		{"descending, duplicates and nulls", listCall{Order: "points.desc", Limit: 3}},
		{"unique order desc", listCall{Order: "id.desc", Limit: 5}},
		{"a text order with a filter", listCall{Order: "status", Filter: map[string]string{"points": "gte.2"}, Limit: 2}},
		{"one record per page", listCall{Order: "points", Limit: 1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tb := newTable(t, taskKinds())
			seedTasks(tb, 40)
			ts, _ := cursorTools(tb)
			task := modelNamed(t, "Task")
			untouched := map[string]bool{}
			for _, r := range tb.rows {
				if ok, _ := matches(tb, r, c.call.Filter); ok {
					untouched[tb.text(r["id"])] = true
				}
			}
			rng := newChurnRand(7)
			seen := map[string]int{}
			deleted := map[string]bool{}
			next, pages := "", 0
			for {
				call := c.call
				call.Cursor = next
				out, err := listAs(ts, testCaller, task, call)
				if err != nil {
					t.Fatalf("page %d: %v", pages, err)
				}
				for _, id := range idsOf(t, out, "id") {
					if seen[id]++; seen[id] > 1 {
						t.Fatalf("page %d: %s came twice", pages, id)
					}
				}
				if next = nextOf(out); next == "" {
					if out["nextCursor"] != nil {
						t.Fatalf("the last page's nextCursor = %v, want null", out["nextCursor"])
					}
					break
				}
				if pages++; pages > 100 {
					t.Fatal("the walk does not end")
				}
				churn(tb, rng, pages, seen, deleted)
			}
			for id := range untouched {
				if !deleted[id] && seen[id] != 1 {
					t.Errorf("%s was there throughout and was seen %d times", id, seen[id])
				}
			}
		})
	}
}

func matches(tb *memTable, r map[string]json.RawMessage, filter map[string]string) (bool, error) {
	for col, expr := range filter {
		op, lit, _ := strings.Cut(expr, ".")
		if !tb.compare(r, col, op, lit) {
			return false, nil
		}
	}
	return true, nil
}

// churn deletes a row already seen and one not yet seen, and inserts rows with order values that
// repeat existing ones, as another client would between two calls.
func churn(tb *memTable, rng *churnRand, round int, seen map[string]int, deleted map[string]bool) {
	for _, r := range tb.rows {
		id := tb.text(r["id"])
		if seen[id] > 0 && round%2 == 0 {
			tb.remove(id)
			deleted[id] = true
			break
		}
	}
	for _, r := range tb.rows {
		if id := tb.text(r["id"]); seen[id] == 0 && rng.Intn(3) == 0 {
			tb.remove(id)
			deleted[id] = true
			break
		}
	}
	for range 2 {
		tb.add(map[string]any{
			"id": fmt.Sprintf("n%03d-%d", round, rng.Intn(1000)), "title": "new", "status": "open",
			"points": pointsOf(rng.Intn(5), 1, 2, 3, nil, 2),
		})
	}
}

// Composite keys extend the tuple compare.
func TestAWalkOverACompositeKeyFollowsTheWholeTuple(t *testing.T) {
	m := Model{Model: "Line", Table: "line", ToolPrefix: "line", Operations: []string{OpRead}, Key: []string{"id", "n"}, Fields: []Field{
		{Name: "id", Type: "text", Readable: true}, {Name: "n", Type: "int4", Readable: true}, {Name: "title", Type: "text", Readable: true},
	}}
	for _, order := range []string{"", "n.desc", "title"} {
		tb := newTable(t, map[string]string{"id": "text", "n": "int", "title": "text"})
		for i := range 30 {
			tb.add(map[string]any{"id": fmt.Sprintf("o%d", i%3), "n": i / 3, "title": []any{"a", "b", nil}[i%3]})
		}
		want := len(tb.rows)
		ts, _ := cursorTools(tb)
		seen := map[string]bool{}
		next := ""
		for pages := 0; pages < 50; pages++ {
			out, err := listAs(ts, testCaller, m, listCall{Order: order, Limit: 4, Cursor: next})
			if err != nil {
				t.Fatalf("order %q: %v", order, err)
			}
			for i, id := range idsOf(t, out, "id") {
				k := id + "/" + idsOf(t, out, "n")[i]
				if seen[k] {
					t.Fatalf("order %q: %s came twice", order, k)
				}
				seen[k] = true
			}
			if next = nextOf(out); next == "" {
				break
			}
		}
		if len(seen) != want {
			t.Errorf("order %q: saw %d of %d rows", order, len(seen), want)
		}
	}
}

func TestTheNextPageFilterIsTheTieBrokenTupleCompare(t *testing.T) {
	task := modelNamed(t, "Task")
	pay := func(lv string, id string) cursorPayload {
		return cursorPayload{LV: json.RawMessage(lv), LK: map[string]json.RawMessage{"id": json.RawMessage(id)}}
	}
	cases := []struct {
		name  string
		order listOrder
		p     cursorPayload
		want  url.Values
	}{
		{"key alone ascending", listOrder{field: "id", dir: asc}, pay(`"t5"`, `"t5"`), url.Values{"id": {"gt.t5"}}},
		{"key alone descending", listOrder{field: "id", dir: desc}, pay(`"t5"`, `"t5"`), url.Values{"id": {"lt.t5"}}},
		{"ascending", listOrder{field: "points", dir: asc}, pay(`2`, `"t5"`),
			url.Values{"or": {`(points.gt."2",and(points.eq."2",id.gt."t5"),points.is.null)`}}},
		{"descending", listOrder{field: "points", dir: desc}, pay(`2`, `"t5"`),
			url.Values{"or": {`(points.lt."2",and(points.eq."2",id.lt."t5"),points.is.null)`}}},
		{"after the last non-null value", listOrder{field: "points", dir: asc}, pay(`null`, `"t5"`),
			url.Values{"points": {"is.null"}, "id": {"gt.t5"}}},
		{"a text value with syntax in it", listOrder{field: "title", dir: asc}, pay(`"a\",b)"`, `"t\\5"`),
			url.Values{"or": {`(title.gt."a\",b)",and(title.eq."a\",b)",id.gt."t\\5"),title.is.null)`}}},
		{"a boolean value", listOrder{field: "status", dir: asc}, pay(`true`, `"t5"`),
			url.Values{"or": {`(status.gt."true",and(status.eq."true",id.gt."t5"),status.is.null)`}}},
	}
	for _, c := range cases {
		got, err := pageAfter(task, c.order, c.p)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got.Encode() != c.want.Encode() {
			t.Errorf("%s:\n got %v\nwant %v", c.name, got, c.want)
		}
	}
}

func TestACompositeKeyAndAnOrderFieldBuildAFlatTuple(t *testing.T) {
	m := Model{Key: []string{"a", "b"}, Fields: []Field{{Name: "a"}, {Name: "b"}, {Name: "v"}}}
	p := cursorPayload{LV: json.RawMessage(`"x"`), LK: map[string]json.RawMessage{"a": json.RawMessage(`1`), "b": json.RawMessage(`2`)}}
	got, err := pageAfter(m, listOrder{field: "v", dir: asc}, p)
	want := `(v.gt."x",and(v.eq."x",a.gt."1"),and(v.eq."x",a.eq."1",b.gt."2"),v.is.null)`
	if err != nil || got.Get("or") != want {
		t.Fatalf("or = %q, %v\nwant %q", got.Get("or"), err, want)
	}
	if off, ok := pgrstlogic.Check(want, func(string) bool { return true }); !ok {
		t.Fatalf("the gateway would refuse it at %q", off)
	}
	// Ordered by a key column, the tuple is the keys with that one first.
	p.LV = json.RawMessage(`2`)
	got, err = pageAfter(m, listOrder{field: "b", dir: desc}, p)
	if err != nil || got.Get("or") != `(b.lt."2",and(b.eq."2",a.lt."1"))` {
		t.Fatalf("or = %q, %v", got.Get("or"), err)
	}
	// A null order value continues with the key tuple alone.
	p.LV = json.RawMessage(`null`)
	got, err = pageAfter(m, listOrder{field: "v", dir: asc}, p)
	if err != nil || got.Get("v") != "is.null" || got.Get("or") != `(a.gt."1",and(a.eq."1",b.gt."2"))` {
		t.Fatalf("null continuation = %v, %v", got, err)
	}
}

func TestACursorWithContentsThatDoNotFitIsRefused(t *testing.T) {
	task := modelNamed(t, "Task")
	good := map[string]json.RawMessage{"id": json.RawMessage(`"t1"`)}
	for name, p := range map[string]cursorPayload{
		"no key":              {LV: json.RawMessage(`1`)},
		"a null key":          {LV: json.RawMessage(`1`), LK: map[string]json.RawMessage{"id": json.RawMessage(`null`)}},
		"an object order":     {LV: json.RawMessage(`{"a":1}`), LK: good},
		"a null key order":    {LV: json.RawMessage(`null`), LK: good},
		"an object as a bare": {LV: json.RawMessage(`[1]`), LK: good},
	} {
		order := listOrder{field: "points", dir: asc}
		if name == "a null key order" {
			order = listOrder{field: "id", dir: asc}
		}
		if _, err := pageAfter(task, order, p); err != errBadCursor {
			t.Errorf("%s: err = %v, want errBadCursor", name, err)
		}
	}
}

func TestTheFirstPageFetchesOneMoreAndAnswersNextCursorAndOrder(t *testing.T) {
	tb := newTable(t, taskKinds())
	seedTasks(tb, 5)
	ts, _ := cursorTools(tb)
	out, err := listAs(ts, testCaller, modelNamed(t, "Task"), listCall{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	q := tb.queries[0]
	if q.Get("limit") != "3" || q.Get("order") != "id.asc.nullslast" {
		t.Errorf("query limit %q order %q, want 3 and id.asc.nullslast", q.Get("limit"), q.Get("order"))
	}
	if got := idsOf(t, out, "id"); !slices.Equal(got, []string{"t000", "t001"}) {
		t.Errorf("records = %v, want the first two", got)
	}
	if out["order"] != "id.asc" || nextOf(out) == "" {
		t.Errorf("answer order %v nextCursor %v", out["order"], out["nextCursor"])
	}
	// The order the caller named is not echoed, and the key breaks ties after it.
	out, _ = listAs(ts, testCaller, modelNamed(t, "Task"), listCall{Order: "points.desc", Limit: 2})
	if _, has := out["order"]; has {
		t.Errorf("order was echoed for a caller who named one: %v", out["order"])
	}
	if got := tb.queries[1].Get("order"); got != "points.desc.nullslast,id.desc" {
		t.Errorf("order sent = %q", got)
	}
	// The last page says there is no more.
	out, _ = listAs(ts, testCaller, modelNamed(t, "Task"), listCall{Limit: 5})
	if v, has := out["nextCursor"]; !has || v != nil {
		t.Errorf("last page nextCursor = %v (present %v), want null", v, has)
	}
}

func TestAnOffsetCallKeepsOffsetPagingAndAnswersNoCursor(t *testing.T) {
	tb := newTable(t, taskKinds())
	seedTasks(tb, 5)
	ts, _ := cursorTools(tb)
	two := 2
	out, err := listAs(ts, testCaller, modelNamed(t, "Task"), listCall{Limit: 2, Offset: &two, Order: "points.desc"})
	if err != nil {
		t.Fatal(err)
	}
	q := tb.queries[0]
	if q.Get("limit") != "2" || q.Get("offset") != "2" || q.Get("order") != "points.desc" {
		t.Errorf("query = %v, want the plain offset call", q)
	}
	if _, has := out["nextCursor"]; has {
		t.Errorf("nextCursor present on an offset call: %v", out["nextCursor"])
	}
	// With no order the key ascending is still used, so offset pages are stable too.
	out, _ = listAs(ts, testCaller, modelNamed(t, "Task"), listCall{Limit: 2, Offset: &two})
	if out["order"] != "id.asc" || tb.queries[1].Get("limit") != "2" {
		t.Errorf("order %v limit %q", out["order"], tb.queries[1].Get("limit"))
	}
	if _, err := listAs(ts, testCaller, modelNamed(t, "Task"), listCall{Offset: &two, Cursor: "x"}); err == nil || !strings.Contains(err.Error(), "cursor and offset cannot be used together") {
		t.Errorf("err = %v, want cursor with offset refused", err)
	}
}

func TestOnlyTheFirstPageCarriesTheCount(t *testing.T) {
	tb := newTable(t, taskKinds())
	seedTasks(tb, 5)
	up := upFunc(func(req mcpserver.UpstreamRequest) (mcpserver.UpstreamResponse, error) {
		resp, _ := tb.Do(context.Background(), req)
		resp.Header = map[string][]string{"Content-Range": {"0-1/5"}}
		return resp, nil
	})
	ts, _ := cursorTools(up)
	first, _ := listAs(ts, testCaller, modelNamed(t, "Task"), listCall{Limit: 2})
	if first["count"] != int64(5) {
		t.Fatalf("first page count = %v", first["count"])
	}
	second, err := listAs(ts, testCaller, modelNamed(t, "Task"), listCall{Limit: 2, Cursor: nextOf(first)})
	if err != nil {
		t.Fatal(err)
	}
	if _, has := second["count"]; has {
		t.Errorf("a later page carries a count: %v", second["count"])
	}
}

// issueFor walks one page and returns the cursor and what to change about it.
func issueFor(t *testing.T, ts toolSet, c mcpserver.Caller, lc listCall) string {
	t.Helper()
	out, err := listAs(ts, c, modelNamed(t, "Task"), lc)
	if err != nil || nextOf(out) == "" {
		t.Fatalf("no cursor: %v %v", out, err)
	}
	return nextOf(out)
}

func TestACursorIsRefusedWhenItIsNotTheCallersOrNotCurrent(t *testing.T) {
	tb := newTable(t, taskKinds())
	seedTasks(tb, 10)
	ts, now := cursorTools(tb)
	task := modelNamed(t, "Task")
	base := listCall{Order: "points", Filter: map[string]string{"status": "eq.open"}, Limit: 2}
	cur := issueFor(t, ts, testCaller, base)

	if _, err := listAs(ts, testCaller, task, withCursor(base, cur)); err != nil {
		t.Fatalf("the same call must be accepted: %v", err)
	}
	otherUser := testCaller
	otherUser.Sub = "u2"
	otherClient := testCaller
	otherClient.ClientID = "other-client"
	otherTenant := testCaller
	otherTenant.Tenant = "proj2"

	flip := func(s string) string {
		b := []byte(s)
		if b[len(b)-2] == 'A' {
			b[len(b)-2] = 'B'
		} else {
			b[len(b)-2] = 'A'
		}
		return string(b)
	}
	body, sig, _ := strings.Cut(cur, ".")
	altered := mustDecode(t, body)
	altered = strings.Replace(altered, `"o":"points"`, `"o":"title"`, 1)
	cases := []struct {
		name   string
		caller mcpserver.Caller
		call   listCall
		cursor string
		clock  time.Duration
		want   string
	}{
		{"a flipped signature", testCaller, base, body + "." + flip(sig), 0, "not valid: it was altered"},
		{"a payload changed under its signature", testCaller, base, base64.RawURLEncoding.EncodeToString([]byte(altered)) + "." + sig, 0, "not valid: it was altered"},
		{"no dot", testCaller, base, "abc", 0, "not valid"},
		{"not base64", testCaller, base, "!!.!!", 0, "not valid"},
		{"a signature of the wrong length", testCaller, base, body + ".AAAA", 0, "not valid"},
		{"another user", otherUser, base, cur, 0, "issued to a different user, client or project"},
		{"another client", otherClient, base, cur, 0, "issued to a different user, client or project"},
		{"another project", otherTenant, base, cur, 0, "issued to a different user, client or project"},
		{"another filter", testCaller, listCall{Order: "points", Filter: map[string]string{"status": "eq.done"}, Limit: 2}, cur, 0, "different order or filter; start again without cursor"},
		{"no filter", testCaller, listCall{Order: "points", Limit: 2}, cur, 0, "different order or filter"},
		{"another order", testCaller, listCall{Order: "points.desc", Filter: base.Filter, Limit: 2}, cur, 0, "different order or filter"},
		{"another field", testCaller, listCall{Order: "title", Filter: base.Filter, Limit: 2}, cur, 0, "different order or filter"},
		{"a different page size is fine, expired is not", testCaller, listCall{Order: "points", Filter: base.Filter, Limit: 7}, cur, 15*time.Minute + time.Second, "expired"},
		{"exactly at its expiry", testCaller, base, cur, 15 * time.Minute, "expired"},
	}
	for _, c := range cases {
		*now = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC).Add(c.clock)
		_, err := listAs(ts, c.caller, task, withCursor(c.call, c.cursor))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to say %q", c.name, err, c.want)
		}
	}
	*now = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC).Add(15*time.Minute - time.Second)
	if _, err := listAs(ts, testCaller, task, withCursor(listCall{Order: "points", Filter: base.Filter, Limit: 7}, cur)); err != nil {
		t.Errorf("a cursor one second before it runs out, with another page size: %v", err)
	}
}

func withCursor(c listCall, cursor string) listCall {
	c.Cursor = cursor
	return c
}

func mustDecode(t *testing.T, s string) string {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A cursor from another project's key does not verify, and neither does one signed with the
// gateway key itself instead of the key derived from it.
func TestACursorIsSignedWithTheKeyDerivedFromTheGatewayKey(t *testing.T) {
	tb := newTable(t, taskKinds())
	seedTasks(tb, 6)
	ts, now := cursorTools(tb)
	cur := issueFor(t, ts, testCaller, listCall{Limit: 2})
	bodyText, sigText, _ := strings.Cut(cur, ".")
	body, sig := []byte(mustDecode(t, bodyText)), []byte(mustDecode(t, sigText))

	derived := hmac.New(sha256.New, []byte("gateway-key-of-proj1"))
	derived.Write([]byte("app-mcp-cursor/v1"))
	mac := hmac.New(sha256.New, derived.Sum(nil))
	mac.Write(body)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		t.Fatal("the signature is not HMAC-SHA256(HMAC-SHA256(gateway key, \"app-mcp-cursor/v1\"), payload)")
	}

	var p cursorPayload
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatal(err)
	}
	want := cursorPayload{
		V: 1, T: string(testCaller.Tenant), Sub: testCaller.Sub, CID: testCaller.ClientID, Exp: now.Add(900 * time.Second).Unix(),
		O: "id", D: "asc", H: filterHash(modelNamed(t, "Task"), listOrder{field: "id", dir: asc}, nil),
		LV: json.RawMessage(`"t001"`), LK: map[string]json.RawMessage{"id": json.RawMessage(`"t001"`)},
	}
	if got, _ := json.Marshal(p); string(got) != string(mustJSON(want)) {
		t.Errorf("payload = %s\n want %s", got, mustJSON(want))
	}

	other := ts
	other.keys = mcpserver.FixedGatewayKey("another-projects-key")
	if _, err := listAs(other, testCaller, modelNamed(t, "Task"), listCall{Limit: 2, Cursor: cur}); err == nil || !strings.Contains(err.Error(), "not valid") {
		t.Errorf("a cursor under another key: err = %v", err)
	}
}

func mustJSON(v cursorPayload) []byte { b, _ := json.Marshal(v); return b }

// The hash is of the order and filter, whatever order the filter's names are written in, and not of
// the page size.
func TestTheFilterHashIsCanonical(t *testing.T) {
	m, o := modelNamed(t, "Task"), listOrder{field: "points", dir: asc}
	a := filterHash(m, o, map[string]string{"a": "eq.1", "b": "eq.2"})
	b := filterHash(m, o, map[string]string{"b": "eq.2", "a": "eq.1"})
	if a != b || len(a) != 64 {
		t.Errorf("hashes %s and %s", a, b)
	}
	if filterHash(m, o, nil) != filterHash(m, o, map[string]string{}) {
		t.Error("no filter and an empty filter must hash alike")
	}
	if filterHash(m, o, nil) == filterHash(m, listOrder{field: "points", dir: desc}, nil) {
		t.Error("the direction must be in the hash")
	}
}

func TestACursorNeedsAGatewayKey(t *testing.T) {
	tb := newTable(t, taskKinds())
	seedTasks(tb, 6)
	ts, _ := cursorTools(tb)
	task := modelNamed(t, "Task")
	for name, keys := range map[string]mcpserver.GatewayKeys{
		"no keys": nil, "an empty key": mcpserver.FixedGatewayKey(""),
	} {
		noKey := ts
		noKey.keys = keys
		if _, err := listAs(noKey, testCaller, task, listCall{Limit: 2}); err == nil || !strings.Contains(err.Error(), "cursor paging is not available") {
			t.Errorf("%s, a page with more: err = %v", name, err)
		}
		if _, err := listAs(noKey, testCaller, task, listCall{Limit: 2, Cursor: "a.b"}); err == nil || !strings.Contains(err.Error(), "cursor paging is not available") {
			t.Errorf("%s, a cursor: err = %v", name, err)
		}
		// A list that fits one page needs no cursor, so it still answers.
		if _, err := listAs(noKey, testCaller, task, listCall{Limit: 10}); err != nil {
			t.Errorf("%s, one page: %v", name, err)
		}
	}
}

// A list that cannot be continued by cursor still answers, and says to use offset.
func TestAListThatCannotBeCursoredSaysSoAndKeepsItsRecords(t *testing.T) {
	task := modelNamed(t, "Task")
	hidden := task
	hidden.Fields = slices.Clone(task.Fields)
	for i := range hidden.Fields {
		if hidden.Fields[i].Name == "points" {
			hidden.Fields[i].Readable = false
		}
	}
	keyless := task
	keyless.Key = nil
	cases := []struct {
		name  string
		m     Model
		rows  string
		order string
		want  string
	}{
		{"an order field with a read rule", hidden, `[{"id":"1","points":null},{"id":"2","points":null}]`, "points", "points is not a field this connection can always read"},
		{"an object in the order field", task, `[{"id":"1","points":{"a":1}},{"id":"2","points":{"a":2}}]`, "points", "points holds a value with no plain text form"},
		{"a null key", task, `[{"id":null},{"id":null}]`, "", "id holds a value with no plain text form"},
		{"a model with no key", keyless, `[{"id":"1"},{"id":"2"}]`, "", ""},
	}
	for _, c := range cases {
		up, _ := rows(200, c.rows)
		ts, _ := cursorTools(up)
		out, err := listAs(ts, testCaller, c.m, listCall{Limit: 1, Order: c.order})
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if c.want == "" {
			if _, has := out["nextCursor"]; has {
				t.Errorf("%s: a keyless model got a nextCursor", c.name)
			}
			continue
		}
		note, _ := out["note"].(string)
		if !strings.Contains(note, c.want) || !strings.Contains(note, "Use offset") || out["nextCursor"] != nil {
			t.Errorf("%s: note %q nextCursor %v", c.name, note, out["nextCursor"])
		}
		if len(out["records"].([]json.RawMessage)) != 1 {
			t.Errorf("%s: the page lost its records", c.name)
		}
	}
	up, _ := rows(200, `["not an object","x"]`)
	ts, _ := cursorTools(up)
	if _, err := listAs(ts, testCaller, task, listCall{Limit: 1}); err == nil || !strings.Contains(err.Error(), "not an object") {
		t.Errorf("a record that is not an object: err = %v", err)
	}
}

// A hostile value in the last row goes into the next page's filter quoted, so it cannot change what
// the filter says: the walk still finds the rest and the gateway's checker still admits it.
func TestHostileValuesInRecordsDoNotChangeTheNextPage(t *testing.T) {
	tb := newTable(t, map[string]string{"id": "text", "title": "text", "status": "text", "points": "int"})
	hostile := []string{`x"),title.eq.a,and(id.eq."`, `a\`, `\"`, `),(`, "a,b.c", `"`, `é世`}
	for i, h := range hostile {
		tb.add(map[string]any{"id": fmt.Sprintf("%d%s", i, h), "title": h, "status": "open", "points": 1})
	}
	ts, _ := cursorTools(tb)
	for _, order := range []string{"title", "id", "title.desc"} {
		seen := map[string]bool{}
		next := ""
		for pages := 0; pages < 20; pages++ {
			out, err := listAs(ts, testCaller, modelNamed(t, "Task"), listCall{Order: order, Limit: 1, Cursor: next})
			if err != nil {
				t.Fatalf("order %s: %v", order, err)
			}
			for _, id := range idsOf(t, out, "id") {
				if seen[id] {
					t.Fatalf("order %s: %q came twice", order, id)
				}
				seen[id] = true
			}
			if next = nextOf(out); next == "" {
				break
			}
		}
		if len(seen) != len(hostile) {
			t.Errorf("order %s: saw %d of %d", order, len(seen), len(hostile))
		}
	}
}

// Through the whole handler: the cursor key is the one the deployment gives the handler.
func TestTheHandlerSignsCursorsWithItsGatewayKeys(t *testing.T) {
	r := newRig(t, nil)
	r.gw.restBody = `[{"id":"1","title":"a","status":"open","points":1},{"id":"2","title":"b","status":"open","points":2}]`
	cs := r.connect(t, token(t, "u1", nil))
	first := structured(t, call(t, cs, "task_list", args{"limit": 1}))
	var cursor string
	if err := json.Unmarshal(first["nextCursor"], &cursor); err != nil || cursor == "" {
		t.Fatalf("nextCursor = %s, %v", first["nextCursor"], err)
	}
	if string(first["order"]) != `"id.asc"` {
		t.Errorf("order = %s", first["order"])
	}
	call(t, cs, "task_list", args{"limit": 1, "cursor": cursor})
	q := query(t, lastRest(t, r).URI)
	if q.Get("id") != "gt.1" || q.Get("limit") != "2" || q.Get("order") != "id.asc.nullslast" {
		t.Errorf("the next page's query = %v", q)
	}
	res := call(t, cs, "task_list", args{"limit": 1, "cursor": cursor, "offset": 0})
	if !res.IsError {
		t.Error("cursor with offset must be a tool error")
	}
}

func TestTheListSchemaOffersACursor(t *testing.T) {
	props := listSchema(modelNamed(t, "Task"))["properties"].(schema)
	c, ok := props["cursor"].(schema)
	if !ok || c["type"] != "string" || !strings.Contains(c["description"].(string), "nextCursor") {
		t.Fatalf("cursor property = %v", props["cursor"])
	}
}

// A cursor that carries a valid signature but is not a version 1 payload is refused like a forged one.
func TestAValidlySignedCursorOfAnotherShapeIsRefused(t *testing.T) {
	ts, _ := cursorTools(newTable(t, taskKinds()))
	key, err := cursorKey(ts, testCaller)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	junk := []byte("not json")
	forged := map[string]string{
		"another version": issue(key, cursorPayload{V: 2}),
		"not JSON":        enc.EncodeToString(junk) + "." + enc.EncodeToString(sign(key, junk)),
	}
	for name, cur := range forged {
		if _, err := listAs(ts, testCaller, modelNamed(t, "Task"), listCall{Cursor: cur}); err == nil || !strings.Contains(err.Error(), "not valid") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestAJSONNullAnswerIsAnEmptyList(t *testing.T) {
	up, _ := rows(200, `null`)
	ts, _ := cursorTools(up)
	out, err := listAs(ts, testCaller, modelNamed(t, "Task"), listCall{})
	if err != nil || len(out["records"].([]json.RawMessage)) != 0 || out["nextCursor"] != nil {
		t.Fatalf("out = %v, %v", out, err)
	}
}

// churnRand is a fixed-sequence generator (a 31-bit linear congruential one) so the churn is the same
// on every run and no math/rand source is involved. It needs no integer conversions.
type churnRand struct{ state int }

func newChurnRand(seed int) *churnRand { return &churnRand{state: seed} }

func (r *churnRand) Intn(n int) int {
	r.state = (r.state*1103515245 + 12345) & 0x7fffffff
	return (r.state >> 8) % n
}

// A cursor holds the last row's order values and key, which mean nothing on another model, so it is
// refused there even when the order and filter are the same.
func TestACursorFromOneModelIsRefusedOnAnother(t *testing.T) {
	tb := newTable(t, taskKinds())
	seedTasks(tb, 6)
	ts, _ := cursorTools(tb)
	cur := issueFor(t, ts, testCaller, listCall{Limit: 2})

	task := modelNamed(t, "Task")
	if _, err := listAs(ts, testCaller, task, listCall{Limit: 2, Cursor: cur}); err != nil {
		t.Fatalf("the cursor does not work on its own model: %v", err)
	}
	for name, edit := range map[string]func(*Model){
		"another model name": func(m *Model) { m.Model = "Job" },
		"another table":      func(m *Model) { m.Table = "jobs" },
		"another schema":     func(m *Model) { m.Schema = "other" },
	} {
		other := task
		edit(&other)
		if _, err := listAs(ts, testCaller, other, listCall{Limit: 2, Cursor: cur}); err == nil || !strings.Contains(err.Error(), "different order or filter") {
			t.Errorf("%s: err = %v, want the cursor refused", name, err)
		}
	}
}
