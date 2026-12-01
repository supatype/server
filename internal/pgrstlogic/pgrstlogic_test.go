package pgrstlogic

import (
	"strings"
	"testing"
)

func exposed(name string) bool { return name == "id" || name == "title" || name == "created_at" }

func TestCheckAdmitsWhatTheBuildersWrite(t *testing.T) {
	good := []string{
		Group(Cond("created_at", "gt", "2026-01-01T00:00:00+00:00"), And(Cond("created_at", "eq", "2026-01-01T00:00:00+00:00"), Cond("id", "gt", "7")), IsNull("created_at")),
		`(id.gt."5")`,
		`(title.gt."x\"),internal_score.eq.1,and(id.eq.\\",id.gt."a,b)")`,
		`(created_at.gt."2026-01-01T00:00:00+00:00",and(created_at.eq."2026-01-01T00:00:00+00:00",id.gt."7"),created_at.is.null)`,
		`(title.eq."a",or(id.eq."1",id.lt."2"))`,
		"(title.is.null,id.is.null)",
	}
	for _, expr := range good {
		if off, ok := Check(expr, exposed); !ok {
			t.Errorf("Check(%q) refused %q, want admitted", expr, off)
		}
	}
}

func TestCheckRefusesAndNamesTheOffender(t *testing.T) {
	cases := []struct{ name, expr, offender string }{
		{"an unexposed column", `(id.eq."1",secret.eq."2")`, "secret"},
		{"an unexposed column in a nested group", `(id.eq."1",and(title.eq."a",secret.gt."2"))`, "secret"},
		{"an operator off the list", "(id.fts.1)", "id.fts.1"},
		{"a negation", "(not.id.eq.1)", "not"},
		{"a negated group", "(not.and(id.eq.1,title.eq.a))", "not"},
		{"three deep", "(and(or(id.eq.1)))", "(nested too deep)"},
		{"a json path column", "(title->a.eq.1)", "title->a.eq.1"},
		{"no group", "id.eq.1", ""},
		{"an empty group", "()", ""},
		{"a trailing comma", "(id.eq.1,)", ""},
		{"text after the group", "(id.eq.1)x", ""},
		{"an unterminated group", "(id.eq.1", ""},
		{"an empty bare value", "(id.eq.)", "id.eq value"},
		{"a value that is missing at the end of the input", "(id.eq.", "id.eq value"},
		{"is with another word", "(id.is.nullx)", "id.is value"},
		{"in is not on the tree list", "(id.in.(1,2))", "id.in."},
		{"a bare paren in a value", "(title.eq.(,secret.eq.1)", "title.eq value"},
		{"a bare brace in a value", "(title.eq.a{b)", ""},
		{"a bare quote in a value", `(title.eq.a"b)`, ""},
		{"a bare backslash in a value", `(title.eq.a\b)`, "title.eq value"},
		{"a quote that is not closed", `(title.eq."abc)`, "title.eq value"},
		{"a quote closed too early", `(title.eq."a"b,secret.eq.1)`, "title.eq value"},
		{"an unknown escape", `(title.eq."a\nb")`, "title.eq value"},
		{"a control character in a quote", "(title.eq.\"a\nb\")", "title.eq value"},
		{"a control character bare", "(title.eq.a\x01b)", "title.eq value"},
		{"a long fragment is cut", `(id.eq."1")` + strings.Repeat("z", 60), "(syntax error"},
		{"a column and nothing else", "(id", "id"},
		{"nothing after the opening paren", "(", "(empty)"},
		{"too long", "(title.eq." + strings.Repeat("a", maxLength) + ")", "(expression too long)"},
		{"too many conditions", "(" + strings.Repeat(`id.eq."1",`, maxConditions) + `id.eq."1")`, "(too many conditions)"},
	}
	for _, c := range cases {
		off, ok := Check(c.expr, exposed)
		if ok {
			t.Errorf("%s: Check(%q) admitted it", c.name, c.expr)
			continue
		}
		if off == "" {
			t.Errorf("%s: offender is empty", c.name)
		}
		if c.offender != "" && !strings.HasPrefix(off, c.offender) {
			t.Errorf("%s: offender = %q, want %q", c.name, off, c.offender)
		}
	}
}

// A hostile value, once quoted, is one literal and nothing else: it is admitted as the one condition
// it was put in, and the same text unquoted is refused where it could read as syntax.
func TestQuotedHostileValuesStayLiterals(t *testing.T) {
	hostile := []string{
		`x"),secret.eq.1,and(id.eq.1`,
		`x\`,
		`x\"`,
		`"`,
		`\\`,
		`),(`,
		`a,b`,
		`a.b.c`,
		"a}b{c",
		"unicode é 世界",
		"",
	}
	for _, v := range hostile {
		for _, expr := range []string{
			Group(Cond("title", "eq", v)),
			Group(Cond("created_at", "gt", v), And(Cond("created_at", "eq", v), Cond("id", "gt", v)), IsNull("created_at")),
		} {
			if off, ok := Check(expr, exposed); !ok {
				t.Errorf("value %q: %q refused at %q", v, expr, off)
			}
			// A column outside the exposed set must still be refused after the hostile value, which
			// is the proof that the value did not end early and swallow the rest.
			if _, ok := Check(strings.TrimSuffix(expr, ")")+",secret.eq.1)", exposed); ok {
				t.Errorf("value %q: a trailing unexposed column was admitted in %q", v, expr)
			}
		}
	}
}

func TestQuoteEscapesOnlyTheQuoteAndTheBackslash(t *testing.T) {
	if got := Quote(`a"b\c`); got != `"a\"b\\c"` {
		t.Fatalf("Quote = %s", got)
	}
	if got := Cond("id", "gt", "5"); got != `id.gt."5"` {
		t.Fatalf("Cond = %s", got)
	}
}

// PostgREST parses a value by its own rules: a quoted string, else a brace group up to the first
// close brace, else everything up to the next comma or close paren, and a cs/cd value is one value.
// Each of these reads as an extra condition on a column that was not exposed, so none may pass.
func TestCheckRefusesWhatPostgRESTReadsAsExtraFilters(t *testing.T) {
	for _, expr := range []string{
		`(title.cs.(x,secret.eq.1))`,
		`(id.gt.1,title.cs.("x,secret.like.a*,and(title.eq.y"))`,
		`(title.cs.{"},secret.like.a*,title.neq.x"})`,
		`(title.cs.("x,secret->>k.eq.1,not.id.in.(select),title.eq.y"))`,
		`(title.eq.x,secret.eq.1)`,
		`(title.eq."x"}secret.eq.1)`,
		`(title.eq."x")secret.eq.1`,
		`(title.eq."x")(secret.eq.1)`,
		`(title.neq."x")`,
		`(title.like."x*")`,
		`(title.is.true)`,
		`(title.is."null")`,
		`(title.eq.null)`,
	} {
		if off, ok := Check(expr, exposed); ok {
			t.Errorf("Check(%q) admitted it (offender %q)", expr, off)
		}
	}
}
