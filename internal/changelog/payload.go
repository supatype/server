package changelog

import (
	"context"
	"encoding/json"

	"github.com/supatype/server/internal/modelhooks"
)

// Delivery is one hook call: changes of one operation on one table in one transaction, all of them or,
// for a large save, one part of them.
type Delivery struct {
	Event    string
	Function string
	View     modelhooks.HookConfigView
	// Depth is stamped on the call, so a hook whose own write fires another hook is counted.
	Depth      int
	DeliveryID string
	Body       []byte
	// Schema, Table and Operation say what the call was for, and RowKeys names the primary key of
	// some of its rows, so a dead letter can be recognised without opening its payload.
	Schema, Table, Operation string
	RowKeys                  json.RawMessage
}

// payload is what the functions worker receives, per the build contract.
type payload struct {
	Table      string             `json:"table"`
	Operation  string             `json:"operation"`
	User       *modelhooks.Claims `json:"user"`
	RequestID  string             `json:"requestId"`
	DeliveryID string             `json:"deliveryId"`
	SaveID     string             `json:"saveId"`
	Part       part               `json:"part"`
	Rows       json.RawMessage    `json:"rows,omitempty"`
	Old        json.RawMessage    `json:"old,omitempty"`
}

// builder turns a transaction into the deliveries it owes.
type builder struct {
	// schema is the one the hook map's table names live in.
	schema string
	hooks  map[string]modelhooks.TableHooksView
	shapes modelhooks.ShapeFunc
	newID  func() string
	// firedOnRequest reads a request-path token from the actor marker and returns the table whose
	// after hook the request path already fired, if the token is genuine. Nil means none are.
	firedOnRequest func(token string) (string, bool)
}

// handles reports whether the listener owns a table's after hooks.
//
// A table with no shape in the manifest is left to the request path. Without its restricted
// columns the listener cannot strip them, and guessing would mean either leaking a column or
// sending a row with holes nobody asked for.
func (b builder) handles(schema, table string) bool {
	if schema != b.schema {
		return false
	}
	view, ok := b.hooks[table]
	if !ok || !hasAfterHook(view) {
		return false
	}
	_, known := b.shapes(table)
	return known
}

func hasAfterHook(view modelhooks.TableHooksView) bool {
	return view[modelhooks.EventAfterChange].Function != "" || view[modelhooks.EventAfterDelete].Function != ""
}

// group is the changes of one operation on one table in one transaction, which is one hook call, or
// several in order when there are too many rows for one.
type group struct {
	schema, table, op, event string
	cfg                      modelhooks.HookConfigEntry
	shape                    modelhooks.TableShape
	// section is which of the transaction's sections holds the changes.
	section int
	// kind counts the sections of the same table before this one. Unlike section, it stays the same when
	// the hooks of another table change between two reads.
	kind int
}

// plan is what a committed transaction owes, before its rows are read back.
type plan struct {
	who    identity
	groups []*group
}

// plan is a group for each of a transaction's sections that a hook wants, in the order each first
// appears.
func (b builder) plan(txn *Txn) plan {
	var p plan
	if txn.Skipped() || len(txn.Sections) == 0 {
		return p
	}
	p.who = b.identity(txn.Actor)
	skipTable := b.requestPathTable(txn.Actor)
	kinds := map[table]int{}
	for i, s := range txn.Sections {
		t := table{s.Schema, s.Table}
		kind := kinds[t]
		kinds[t]++
		if s.Table == skipTable {
			continue
		}
		if g := b.newGroup(i, s); g != nil {
			g.kind = kind
			p.groups = append(p.groups, g)
		}
	}
	return p
}

// requestPathTable is the table whose after hook the request path already fired for this
// transaction, or "" for none. The request path fires while the listener's status is still being
// settled, and without this the same write would be delivered twice.
func (b builder) requestPathTable(actor *Actor) string {
	if actor == nil || actor.RequestPath == "" || b.firedOnRequest == nil {
		return ""
	}
	table, ok := b.firedOnRequest(actor.RequestPath)
	if !ok {
		return ""
	}
	return table
}

func (b builder) newGroup(section int, s Section) *group {
	event := eventFor(s.Op)
	cfg := b.hooks[s.Table][event]
	shape, known := b.shapes(s.Table)
	if cfg.Function == "" || !known || s.Schema != b.schema {
		return nil
	}
	return &group{schema: s.Schema, table: s.Table, op: s.Op, event: event, cfg: cfg, shape: shape, section: section}
}

// renderer turns decoded rows into the JSON PostgREST would return for them.
type renderer interface {
	render(ctx context.Context, schema, table string, rows []map[string]json.RawMessage) ([]map[string]json.RawMessage, error)
}

// identity is who a transaction's deliveries say made the write.
type identity struct {
	user      *modelhooks.Claims
	requestID string
	depth     int
}

// identity reads the actor marker into what the deliveries carry.
//
// A marker with no subject is an anonymous caller, which the request path also reports as null.
func (b builder) identity(actor *Actor) identity {
	if actor == nil {
		return identity{requestID: b.newID()}
	}
	who := identity{requestID: actor.RequestID, depth: max(actor.Depth, 0)}
	if who.requestID == "" {
		who.requestID = b.newID()
	}
	if actor.Sub != "" {
		who.user = &modelhooks.Claims{Sub: actor.Sub, Role: actor.Role, Email: actor.Email}
	}
	return who
}

// oldRow is the row before the change. Without REPLICA IDENTITY FULL an update that kept its key
// carries no old row at all, and the key is all Postgres can say about it.
func oldRow(c Change) map[string]json.RawMessage {
	if c.Old != nil {
		return c.Old
	}
	return pick(c.Row, c.Key)
}

// pick is the named columns of a row, leaving out any it does not carry.
func pick(row map[string]json.RawMessage, columns []string) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(columns))
	for _, name := range columns {
		if v, ok := row[name]; ok {
			out[name] = v
		}
	}
	return out
}

func eventFor(op string) string {
	if op == "delete" {
		return modelhooks.EventAfterDelete
	}
	return modelhooks.EventAfterChange
}
