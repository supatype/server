package changelog

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// readTxn is a transaction with the batch that holds its rows.
type readTxn struct {
	*Txn
	read *batch
}

// changes is every change the transaction kept, in order.
func (r readTxn) changes(t *testing.T) []Change {
	t.Helper()
	var out []Change
	if err := r.read.each(r.Txn, nil, func(c Change, _ int) error { out = append(out, c); return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

// feedWith runs records through an assembler that wants the given tables.
func feedWith(t *testing.T, wants func(schema, table string) bool, records ...string) *batch {
	t.Helper()
	read := &batch{changes: newSpool()}
	t.Cleanup(read.close)
	asm := newAssembler(wants, read.changes)
	for _, r := range records {
		txn, err := asm.feed([]byte(r))
		if err != nil {
			t.Fatalf("feed %s: %v", r, err)
		}
		if txn != nil {
			read.txns = append(read.txns, txn)
		}
	}
	if err := read.changes.seal(); err != nil {
		t.Fatal(err)
	}
	return read
}

// stubTxn describes a transaction by its changes.
type stubTxn struct {
	lsn     string
	skip    bool
	changes []Change
}

// batchOf stores transactions the way the assembler does.
func batchOf(t *testing.T, txns ...stubTxn) *batch {
	t.Helper()
	read := &batch{changes: newSpool()}
	t.Cleanup(read.close)
	actions := map[string]string{"insert": "I", "update": "U", "delete": "D"}
	for _, s := range txns {
		txn := &Txn{CommitLSN: s.lsn, skipSeen: s.skip, from: read.changes.size}
		for _, c := range s.changes {
			rec := record{Action: actions[c.Op], Schema: c.Schema, Table: c.Table}
			for _, name := range c.Key {
				rec.PK = append(rec.PK, column{Name: name})
			}
			stored, err := json.Marshal(storedChange{Row: c.Row, Old: c.Old})
			if err != nil {
				t.Fatal(err)
			}
			if err := read.changes.add(txn.count(rec), stored); err != nil {
				t.Fatal(err)
			}
		}
		txn.to = read.changes.size
		read.txns = append(read.txns, txn)
	}
	if err := read.changes.seal(); err != nil {
		t.Fatal(err)
	}
	return read
}

// inserts is n inserted posts, each with a title of pad bytes.
func inserts(n, pad int) []Change {
	title, _ := json.Marshal(strings.Repeat("x", pad))
	out := make([]Change, n)
	for i := range out {
		id, _ := json.Marshal(i + 1)
		out[i] = Change{Schema: "public", Table: "posts", Op: "insert", Key: []string{"id"}, Row: map[string]json.RawMessage{"id": id, "title": title}}
	}
	return out
}

// deliveriesOf is every call a batch owes, encoded.
func deliveriesOf(t *testing.T, b builder, read *batch, r renderer) []Delivery {
	t.Helper()
	calls := newSpool()
	t.Cleanup(calls.close)
	owed, err := b.series(context.Background(), read, r, calls)
	if err != nil {
		t.Fatal(err)
	}
	var out []Delivery
	for _, s := range owed {
		for i := range s.count() {
			d, err := s.delivery(i)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, d)
		}
	}
	return out
}

// deliveryRun is calls already encoded, sent in order as one save's are.
type deliveryRun []Delivery

func (r deliveryRun) count() int                       { return len(r) }
func (r deliveryRun) delivery(i int) (Delivery, error) { return r[i], nil }

// singles is each delivery as a save of its own.
func singles(ds ...Delivery) []orderedCalls {
	out := make([]orderedCalls, len(ds))
	for i, d := range ds {
		out[i] = deliveryRun{d}
	}
	return out
}
