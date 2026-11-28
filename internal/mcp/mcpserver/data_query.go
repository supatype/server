package mcpserver

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// List limits. An agent that wants more pages through with offset.
const (
	defaultListLimit = 20
	maxListLimit     = 100
)

// filterOperators are the PostgREST operators a filter may use. Anything else,
// negation and quantifiers included, is refused so a value can only ever be a
// comparison on one column.
var filterOperators = []string{"eq", "neq", "gt", "gte", "lt", "lte", "like", "ilike", "is", "in", "cs", "cd"}

// reservedParams are query parameters with a meaning of their own to PostgREST.
// A column called one of these cannot be filtered, since its filter would be
// read as the control parameter instead.
var reservedParams = []string{"select", "order", "limit", "offset", "and", "or", "not", "on_conflict", "columns"}

// listQuery is the part of list_records that becomes the URL query.
type listQuery struct {
	Filter  map[string]string
	Order   string
	Limit   *int
	Offset  *int
	Columns []string
}

func (m ModelDetail) hasField(name string) bool {
	return slices.ContainsFunc(m.Fields, func(f FieldSummary) bool { return f.Name == name })
}

func (m ModelDetail) fieldNames() string {
	names := make([]string, 0, len(m.Fields))
	for _, f := range m.Fields {
		names = append(names, f.Name)
	}
	return strings.Join(names, ", ")
}

func (m ModelDetail) requireField(name, what string) error {
	if !m.hasField(name) {
		return fmt.Errorf("%s %q is not a field of model %q (fields: %s)", what, name, m.Name, m.fieldNames())
	}
	return nil
}

// buildListQuery validates a list request against the model and turns it into
// query parameters. Everything that reaches the URL is a field name checked
// against the model, an operator from the allow-list, or a number.
func buildListQuery(m ModelDetail, in listQuery) (url.Values, error) {
	q := url.Values{}
	if err := addFilters(q, m, in.Filter); err != nil {
		return nil, err
	}
	if err := addColumns(q, m, in.Columns); err != nil {
		return nil, err
	}
	if in.Order != "" {
		order, err := parseOrder(m, in.Order)
		if err != nil {
			return nil, err
		}
		q.Set("order", order)
	}
	return q, addPaging(q, in.Limit, in.Offset)
}

func addFilters(q url.Values, m ModelDetail, filter map[string]string) error {
	names := make([]string, 0, len(filter))
	for name := range filter {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := m.requireField(name, "filter column"); err != nil {
			return err
		}
		if slices.Contains(reservedParams, name) {
			return fmt.Errorf("filter column %q cannot be filtered: its name is reserved by the query syntax", name)
		}
		if err := checkOperator(name, filter[name]); err != nil {
			return err
		}
		q.Set(name, filter[name])
	}
	return nil
}

// checkOperator requires "<operator>.<value>" with the operator on the list.
func checkOperator(column, expr string) error {
	op, _, found := strings.Cut(expr, ".")
	if !found || !slices.Contains(filterOperators, op) {
		return fmt.Errorf("filter on %q must be <operator>.<value> with operator one of %s, got %q",
			column, strings.Join(filterOperators, ", "), expr)
	}
	return nil
}

func addColumns(q url.Values, m ModelDetail, columns []string) error {
	if len(columns) == 0 {
		return nil
	}
	for _, c := range columns {
		if err := m.requireField(c, "column"); err != nil {
			return err
		}
	}
	q.Set("select", strings.Join(columns, ","))
	return nil
}

// parseOrder accepts a field name with an optional .asc or .desc.
func parseOrder(m ModelDetail, order string) (string, error) {
	field, dir := order, ""
	if i := strings.LastIndexByte(order, '.'); i >= 0 {
		field, dir = order[:i], order[i+1:]
		if dir != "asc" && dir != "desc" {
			return "", fmt.Errorf("order %q must be a field name with an optional .asc or .desc", order)
		}
	}
	if err := m.requireField(field, "order field"); err != nil {
		return "", err
	}
	if dir == "" {
		return field, nil
	}
	return field + "." + dir, nil
}

func addPaging(q url.Values, limit, offset *int) error {
	n := defaultListLimit
	if limit != nil {
		n = *limit
	}
	if n < 1 || n > maxListLimit {
		return fmt.Errorf("limit must be between 1 and %d, got %d", maxListLimit, n)
	}
	q.Set("limit", strconv.Itoa(n))
	if offset != nil {
		if *offset < 0 {
			return fmt.Errorf("offset must be 0 or more, got %d", *offset)
		}
		q.Set("offset", strconv.Itoa(*offset))
	}
	return nil
}

// keyQuery selects one record by its key column.
func keyQuery(m ModelDetail, id string) (url.Values, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("id is required")
	}
	return url.Values{m.PrimaryKey: {"eq." + id}}, nil
}

// versionsTable is the table that holds a drafts model's version history.
func versionsTable(table string) string { return table + "_versions" }

// parseTotal reads the row total from a PostgREST Content-Range header
// ("0-19/57"). It is nil when the header is absent or the total is unknown.
func parseTotal(h http.Header) *int64 {
	_, total, found := strings.Cut(h.Get("Content-Range"), "/")
	if !found {
		return nil
	}
	n, err := strconv.ParseInt(total, 10, 64)
	if err != nil {
		return nil
	}
	return &n
}
