// Package graphqllimits enforces the GraphQL settings a project owner sets in Studio
// (introspection on or off, maximum query depth, maximum rows) on /graphql/v1.
//
// pg_graphql runs inside Postgres and has no hook for any of the three, so the gateway
// enforces them: it reads the query before it is forwarded and the response before it is
// returned. The limits are read per request, so a change takes effect without a restart.
package graphqllimits

import (
	"fmt"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// Limits are the settings to enforce. A zero MaxDepth or MaxRows means no limit.
type Limits struct {
	Introspection bool
	MaxDepth      int
	MaxRows       int
}

// Refusal is why a query was not forwarded.
type Refusal struct {
	Code    string
	Message string
}

func (r *Refusal) Error() string { return r.Message }

const (
	CodeIntrospectionDisabled = "graphql_introspection_disabled"
	CodeDepthExceeded         = "graphql_max_depth_exceeded"
	CodeInvalidQuery          = "graphql_invalid_query"
)

// Check parses query and returns a Refusal when it breaks a limit, nil when it may go on.
// A query that does not parse is refused too: it cannot be shown to be within the limits.
func Check(query string, l Limits) *Refusal {
	doc, err := parser.ParseQuery(&ast.Source{Name: "request", Input: query})
	if err != nil {
		return &Refusal{Code: CodeInvalidQuery, Message: "the GraphQL query could not be parsed: " + err.Error()}
	}
	fragments := map[string]*ast.FragmentDefinition{}
	for _, f := range doc.Fragments {
		fragments[f.Name] = f
	}
	w := walker{limits: l, fragments: fragments}
	for _, op := range doc.Operations {
		if r := w.selectionSet(op.SelectionSet, 0, nil); r != nil {
			return r
		}
	}
	return nil
}

type walker struct {
	limits    Limits
	fragments map[string]*ast.FragmentDefinition
}

func isIntrospectionField(name string) bool { return name == "__schema" || name == "__type" }

// selectionSet checks every field under set. depth is the number of field levels above it.
// active holds the fragments being expanded, so a fragment that spreads itself ends the walk.
func (w *walker) selectionSet(set ast.SelectionSet, depth int, active []string) *Refusal {
	for _, sel := range set {
		var r *Refusal
		switch s := sel.(type) {
		case *ast.Field:
			r = w.field(s, depth, active)
		case *ast.InlineFragment:
			r = w.selectionSet(s.SelectionSet, depth, active)
		case *ast.FragmentSpread:
			r = w.spread(s, depth, active)
		}
		if r != nil {
			return r
		}
	}
	return nil
}

func (w *walker) field(f *ast.Field, depth int, active []string) *Refusal {
	if isIntrospectionField(f.Name) {
		if !w.limits.Introspection {
			return &Refusal{Code: CodeIntrospectionDisabled, Message: "GraphQL introspection is disabled for this project"}
		}
		// Introspection is nested by design (type references wrap one another), so the depth
		// limit, which protects against expensive data queries, does not apply beneath it.
		return nil
	}
	level := depth + 1
	if w.limits.MaxDepth > 0 && level > w.limits.MaxDepth {
		return &Refusal{
			Code:    CodeDepthExceeded,
			Message: fmt.Sprintf("the query is nested deeper than the maximum query depth of %d", w.limits.MaxDepth),
		}
	}
	return w.selectionSet(f.SelectionSet, level, active)
}

func (w *walker) spread(s *ast.FragmentSpread, depth int, active []string) *Refusal {
	for _, name := range active {
		if name == s.Name {
			return &Refusal{Code: CodeInvalidQuery, Message: "the GraphQL query spreads fragment " + s.Name + " into itself"}
		}
	}
	def, ok := w.fragments[s.Name]
	if !ok {
		return &Refusal{Code: CodeInvalidQuery, Message: "the GraphQL query uses an undefined fragment " + s.Name}
	}
	return w.selectionSet(def.SelectionSet, depth, append(active, s.Name))
}
