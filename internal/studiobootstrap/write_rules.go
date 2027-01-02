package studiobootstrap

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/supatype/server/internal/data"
)

const (
	// writeRulesTTL bounds how old the rules behind an "allow" may be, as identityScopeTTL does.
	writeRulesTTL = 30 * time.Second
	// writeRulesDenyAge bounds how old the rules behind a refusal may be. A push that opens a table
	// must not leave its writers refused for a whole TTL, and a flood of refused writes still costs one
	// read a second at most.
	writeRulesDenyAge = time.Second
)

// tableWriteRules is each table's access rules by operation ("create", "update", "delete").
type tableWriteRules map[string]map[string]json.RawMessage

var writeRules = classification[tableWriteRules]{ttl: writeRulesTTL}

// WriteDenied reports whether the schema's rules refuse caller every write of kind op ("create",
// "update" or "delete") to table, whatever the row. It is false for anything less certain: a rule that
// depends on the row, a table the schema gives no rules, and a schema that cannot be read. The database
// still decides each of those.
func WriteDenied(ctx context.Context, resources *data.Resources, table, op string, caller Caller) bool {
	derive := func(ast []byte) (tableWriteRules, error) { return writeRulesOf(ctx, resources, ast) }
	rules, ok := writeRules.get(ctx, resources, derive)
	if !ok || !rules.deny(table, op, caller) {
		return false
	}
	rules, ok = writeRules.getWithin(ctx, resources, writeRulesDenyAge, derive)
	return ok && rules.deny(table, op, caller)
}

func (t tableWriteRules) deny(table, op string, caller Caller) bool {
	rules, ok := t[table]
	return ok && Evaluate(rules[op], caller) == VerdictDeny
}

// writeRulesOf reads the rules from the schema, less the tables somebody opened with SQL of their own.
func writeRulesOf(ctx context.Context, resources *data.Resources, ast []byte) (tableWriteRules, error) {
	rules, err := writeRulesFromAST(ast)
	if err != nil {
		return nil, err
	}
	opened, err := tablesOpenedByHand(ctx, resources)
	if err != nil {
		return nil, err
	}
	for _, table := range opened {
		delete(rules, table)
	}
	return rules, nil
}

// writeRulesFromAST is the pure half: snapshot bytes in, each table's rules out. A model that declares
// no access at all is left out, as its policies are not read from a rule.
func writeRulesFromAST(raw []byte) (tableWriteRules, error) {
	var shape astShape
	if err := json.Unmarshal(raw, &shape); err != nil {
		return nil, err
	}
	rules := make(tableWriteRules, len(shape.Models))
	for _, m := range shape.Models {
		if len(m.Annotations.Platform.Access) == 0 {
			continue
		}
		table := m.Annotations.DB.TableName
		if table == "" {
			table = m.Name
		}
		rules[table] = m.Annotations.Platform.Access
	}
	return rules, nil
}

// openedByHandSQL lists the tables whose writes the schema's rules do not fully decide: row security is
// off, or a permissive policy that a push did not make also admits writes. Postgres admits a row that
// any one permissive policy admits, so the schema's rule refusing it proves nothing there.
const openedByHandSQL = `
	SELECT DISTINCT c.relname::text
	  FROM pg_class c
	  JOIN pg_namespace n ON n.oid = c.relnamespace
	 WHERE c.relkind IN ('r', 'p')
	   AND n.nspname NOT LIKE 'pg\_%' AND n.nspname NOT LIKE '\_%'
	   AND n.nspname NOT IN ('information_schema', 'auth', 'storage', 'realtime')
	   AND (NOT c.relrowsecurity OR EXISTS (
	         SELECT 1 FROM pg_policy p
	          WHERE p.polrelid = c.oid AND p.polpermissive AND p.polcmd IN ('a', 'w', 'd', '*')
	            AND p.polname::text <> ALL (ARRAY[
	                  c.relname || '_insert', c.relname || '_update', c.relname || '_delete',
	                  c.relname || '_service_role', c.relname || '_studio_write'])))`

func tablesOpenedByHand(ctx context.Context, resources *data.Resources) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	pool, err := resources.AdminPool()
	if err != nil {
		return nil, err
	}
	// A query that failed hands its error to CollectRows.
	rows, _ := pool.Query(ctx, openedByHandSQL)
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
