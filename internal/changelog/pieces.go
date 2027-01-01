package changelog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/supatype/server/internal/modelhooks"
)

const (
	// DefaultRowsPerCall is how many rows one after-hook call carries when the hook sets no number.
	DefaultRowsPerCall = 100
	// MaxRowsPerCall is the most a hook may ask for. `supatype push` refuses more.
	MaxRowsPerCall = 1000
	// maxPieceBytes bounds the rows of one call. It leaves room for the rest of the payload, so a call
	// of more than one row always fits in a dead letter and can be replayed.
	maxPieceBytes = MaxStoredPayload - 16<<10
)

// rowsPerCall is the hook's own number of rows a call, kept within what is allowed.
func rowsPerCall(cfg modelhooks.HookConfigEntry) int {
	if cfg.RowsPerCall <= 0 {
		return DefaultRowsPerCall
	}
	return min(cfg.RowsPerCall, MaxRowsPerCall)
}

// part says which of a save's calls one is. A save small enough for one call is part 1 of 1.
type part struct {
	Number int  `json:"number"`
	Total  int  `json:"total"`
	Last   bool `json:"last"`
}

// pieceRows is one call's rows, rendered, stripped and encoded. The spool holds each list as its own
// record, tagged with its place here.
type pieceRows [3]json.RawMessage

const (
	pieceNew = iota
	pieceOld
	pieceKeys
)

// piece is where one call's rows are in the spool, and which rows of the group they are.
type piece struct {
	from, to    int64
	first, rows int
}

// series is every call one group owes, sent in order.
type series struct {
	commitLSN string
	who       identity
	group     *group
	pieces    []piece
	spool     *spool
}

func (s *series) count() int { return len(s.pieces) }

// rows is how many rows the pieces so far hold.
func (s *series) rows() int {
	if len(s.pieces) == 0 {
		return 0
	}
	last := s.pieces[len(s.pieces)-1]
	return last.first + last.rows
}

// saveID names the group's save: commit LSN, table and operation. Every call of it carries this.
func (s *series) saveID() string {
	return s.commitLSN + ":" + s.group.schema + "." + s.group.table + ":" + s.group.op
}

// lane is the hook the save is for.
func (s *series) lane() lane {
	return lane{schema: s.group.schema, table: s.group.table, function: s.group.cfg.Function}
}

// table is the table the save is of.
func (s *series) table() table { return s.lane().of() }

// place is where the save is among those of its table. Its lsn is 0 when that cannot be read.
func (s *series) place() place {
	at, _ := ParseLSN(s.commitLSN)
	return place{at, s.group.kind}
}

// queued describes the save for the queue.
func (s *series) queued() queuedSave {
	g := s.group
	return queuedSave{
		lane: s.lane(), key: s.saveID(), commitLSN: s.commitLSN, kind: g.kind, operation: g.op, event: g.event,
		depth: s.who.depth + 1, view: modelhooks.HookConfigView{TimeoutMs: g.cfg.TimeoutMs, OnUnavailable: g.cfg.OnUnavailable},
	}
}

// deliveryID names one call: the save's id, and for a save sent in parts the rows
// it carries, counted from 1. Naming the rows rather than the part keeps the id true if the hook's
// rows per call changes between two deliveries of one save.
func (s *series) deliveryID(p piece) string {
	if len(s.pieces) == 1 {
		return s.saveID()
	}
	return fmt.Sprintf("%s:%d-%d", s.saveID(), p.first+1, p.first+p.rows)
}

// delivery reads one call back and encodes it.
func (s *series) delivery(i int) (Delivery, error) {
	p, g := s.pieces[i], s.group
	var rows pieceRows
	err := s.spool.read(p.from, p.to, nil, func(list int, rec []byte) error {
		rows[list] = rec
		return nil
	})
	if err != nil {
		return Delivery{}, err
	}
	id := s.deliveryID(p)
	body, err := json.Marshal(payload{
		Table: g.table, Operation: g.op, User: s.who.user, RequestID: s.who.requestID, DeliveryID: id, SaveID: s.saveID(),
		Part: part{Number: i + 1, Total: len(s.pieces), Last: i+1 == len(s.pieces)},
		Rows: rows[pieceNew], Old: rows[pieceOld],
	})
	if err != nil {
		return Delivery{}, err
	}
	return Delivery{
		Event:      g.event,
		Function:   g.cfg.Function,
		View:       modelhooks.HookConfigView{TimeoutMs: g.cfg.TimeoutMs, OnUnavailable: g.cfg.OnUnavailable},
		Depth:      s.who.depth + 1,
		DeliveryID: id,
		Body:       body,
		Schema:     g.schema, Table: g.table, Operation: g.op,
		RowKeys: rows[pieceKeys],
	}, nil
}

// cutter turns one group's changes into pieces, holding one piece of rows at a time.
type cutter struct {
	series *series
	render renderer
	// rows and old are aligned by index: old[i] is the row rows[i] replaced.
	rows, old []map[string]json.RawMessage
	bytes     int
}

// add takes the next change, writing out the piece so far when the change would not fit in it.
func (c *cutter) add(ctx context.Context, change Change, size int) error {
	held := max(len(c.rows), len(c.old))
	if held > 0 && (held >= rowsPerCall(c.series.group.cfg) || c.bytes+size > maxPieceBytes) {
		if err := c.flush(ctx); err != nil {
			return err
		}
	}
	c.bytes += size
	if change.Row != nil {
		c.rows = append(c.rows, change.Row)
	}
	if change.Op != "insert" {
		c.old = append(c.old, oldRow(change))
	}
	return nil
}

// flush renders, strips and stores the rows held.
func (c *cutter) flush(ctx context.Context) error {
	g := c.series.group
	rows, err := c.rendered(ctx, c.rows)
	if err != nil {
		return err
	}
	old, err := c.rendered(ctx, c.old)
	if err != nil {
		return err
	}
	c.rows, c.old, c.bytes = nil, nil, 0
	return c.store(g.shape.StripAll(g.event, rows), g.shape.StripAll(g.event, old))
}

// rendered is rows as PostgREST would return them. Rows that cannot be rendered, say because the
// table was dropped since the change, keep the values as decoded rather than losing their delivery.
// A lost session or an ended context is an error instead: the batch is read again from the start.
func (c *cutter) rendered(ctx context.Context, rows []map[string]json.RawMessage) ([]map[string]json.RawMessage, error) {
	if c.render == nil || len(rows) == 0 {
		return rows, nil
	}
	g := c.series.group
	out, err := c.render.render(ctx, g.schema, g.table, rows)
	if errors.Is(err, errSessionLost) || ctx.Err() != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	if err != nil {
		renderFailed(g.table, err)
		return rows, nil
	}
	return out, nil
}

// store writes one piece, or two halves when rendering made it larger than a call may be. A single
// row is never cut, whatever its size.
func (c *cutter) store(rows, old []map[string]json.RawMessage) error {
	n := max(len(rows), len(old))
	if n == 0 {
		return nil
	}
	lists, err := encodeRows(c.series.group.shape.PrimaryKey, rows, old)
	if err != nil {
		return err
	}
	if len(lists[pieceNew])+len(lists[pieceOld]) > maxPieceBytes && n > 1 {
		rowsHead, rowsTail := splitAt(rows, n/2)
		oldHead, oldTail := splitAt(old, n/2)
		if err := c.store(rowsHead, oldHead); err != nil {
			return err
		}
		return c.store(rowsTail, oldTail)
	}
	s := c.series
	from := s.spool.size
	for list, rec := range lists {
		if rec == nil {
			continue
		}
		if err := s.spool.add(list, rec); err != nil {
			return err
		}
	}
	s.pieces = append(s.pieces, piece{from: from, to: s.spool.size, first: s.rows(), rows: n})
	return nil
}

// splitAt cuts rows in two. Rows that are not there, as an insert's old ones are not, stay that way.
func splitAt(rows []map[string]json.RawMessage, n int) (head, tail []map[string]json.RawMessage) {
	n = min(n, len(rows))
	return rows[:n], rows[n:]
}

// encodeRows is a piece's lists as JSON. A list with no rows is left out.
func encodeRows(key []string, rows, old []map[string]json.RawMessage) (pieceRows, error) {
	out := pieceRows{pieceKeys: rowKeys(key, rows, old)}
	for list, held := range [][]map[string]json.RawMessage{pieceNew: rows, pieceOld: old} {
		if len(held) == 0 {
			continue
		}
		rec, err := json.Marshal(held)
		if err != nil {
			return out, err
		}
		out[list] = rec
	}
	return out, nil
}

// rowKeys is the primary key of the first rows, as a JSON array. A delete has only its old rows to
// name.
func rowKeys(key []string, rows, old []map[string]json.RawMessage) json.RawMessage {
	if len(rows) == 0 {
		rows = old
	}
	n := min(len(rows), maxRowKeys)
	keys := make([]map[string]json.RawMessage, 0, n)
	for _, r := range rows[:n] {
		keys = append(keys, pick(r, key))
	}
	// The values are decoded JSON, which always marshals; newDeadLetter turns an empty result into [].
	out, _ := json.Marshal(keys)
	return out
}

// series cuts every call a batch owes into out. Rendering needs the session the slot was read on, so
// it happens after the read and before the first call.
func (b builder) series(ctx context.Context, read *batch, r renderer, out *spool) ([]*series, error) {
	var all []*series
	for _, txn := range read.txns {
		p := b.plan(txn)
		for _, g := range p.groups {
			s := &series{commitLSN: txn.CommitLSN, who: p.who, group: g, spool: out}
			c := cutter{series: s, render: r}
			want := func(section int) bool { return section == g.section }
			if err := read.each(txn, want, func(change Change, size int) error { return c.add(ctx, change, size) }); err != nil {
				return nil, err
			}
			if err := c.flush(ctx); err != nil {
				return nil, err
			}
			all = append(all, s)
		}
	}
	return all, out.seal()
}
