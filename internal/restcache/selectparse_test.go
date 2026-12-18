package restcache

import (
	"reflect"
	"testing"
)

func TestEmbeddedTablesReadsWhatPostgRESTEmbeds(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{"no select", "id=eq.1", []string{}},
		{"empty select", "select=", []string{}},
		{"columns only", "select=id,name", []string{}},
		{"star", "select=*", []string{}},
		{"one embed", "select=*,company(*)", []string{"company"}},
		{"an alias", "select=id,boss:company(name)", []string{"company"}},
		{"a hint", "select=id,company!job_post_company_fkey(name)", []string{"company"}},
		{"inner", "select=id,company!inner(name)", []string{"company"}},
		{"a hint and inner", "select=id,company!fk!inner(name)", []string{"company"}},
		{"an alias with a hint", "select=id,boss:company!inner(name)", []string{"company"}},
		{"nested", "select=id,company(name,country(code))", []string{"company", "country"}},
		{"deeply nested", "select=a(b(c(d(*))))", []string{"a", "b", "c", "d"}},
		{"spread", "select=id,...company(name)", []string{"company"}},
		{"spread with a hint", "select=id,...company!inner(name)", []string{"company"}},
		{"several", "select=id,company(*),tag(*)", []string{"company", "tag"}},
		{"repeated", "select=company(a),x:company(b)", []string{"company"}},
		{"sorted", "select=zeta(*),alpha(*)", []string{"alpha", "zeta"}},
		{"an empty embed", "select=id,company()", []string{"company"}},
		{"an encoded select", "select=id%2Ccompany%28%2A%29", []string{"company"}},
		{"a cast", "select=id::text,created_at::date", []string{}},
		{"a json path", "select=data->a->>b", []string{}},
		{"an aggregate", "select=price.sum()", []string{}},
		{"an aggregate with a cast", "select=price.sum()::int", []string{}},
		{"a count", "select=count()", []string{}},
		{"an aliased aggregate", "select=total:price.sum(),company(name)", []string{"company"}},
		{"filters do not embed", "select=id&company.name=eq.x", []string{}},
		{"two select parameters", "select=a(*)&select=b(*)", []string{"a", "b"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := EmbeddedTables(c.query)
			if !ok {
				t.Fatalf("EmbeddedTables(%q) refused, want %v", c.query, c.want)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("EmbeddedTables(%q) = %v, want %v", c.query, got, c.want)
			}
		})
	}
}

// What cannot be read with certainty is refused: a table missed here is a table whose writes would
// never clear the answer.
func TestEmbeddedTablesRefusesWhatItCannotRead(t *testing.T) {
	for _, query := range []string{
		"select=company(",
		"select=company(*",
		"select=*)",
		"select=company(*))",
		"select=id,,name",
		"select=id,",
		"select=,id",
		"select=(*)",
		`select="my table"(*)`,
		`select=company("a,b")`,
		"select=my-table(*)",
		"select=company!(*)",
		"select=company!!inner(*)",
		"select=1company(*)",
		"select=a.b(*)",
		"select=company(*)x",
		"select=company(*)::text",
		"select=a(b(c(d(e(f(g(h(i(j(*)))))))))))",
		"select=%zz",
		"select=schema.company(*)",
	} {
		if got, ok := EmbeddedTables(query); ok {
			t.Errorf("EmbeddedTables(%q) = %v, want it refused", query, got)
		}
	}
}
