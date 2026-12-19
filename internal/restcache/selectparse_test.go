package restcache

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/supatype/server/internal/tablefeed"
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

func TestReadOfNamesEveryColumnAndEmbedARequestUses(t *testing.T) {
	cases := []struct {
		name, query string
		embeds      []tablefeed.Embed
		cols        []tablefeed.ColumnUse
	}{
		{"nothing named", "", nil, nil},
		{"select columns, casts and json paths", "select=id,n:name::text,data->a->>b",
			nil, uses("post:id", "post:name", "post:data")},
		{"an aggregate names its column", "select=price.sum(),count()", nil, uses("post:price")},
		{"nested embeds carry their parent", "select=id,company(name,country(code))",
			[]tablefeed.Embed{{Parent: "post", Table: "company"}, {Parent: "company", Table: "country"}},
			uses("post:id", "company:name", "country:code")},
		{"hints are kept", "select=company!fk!inner(name)",
			[]tablefeed.Embed{{Parent: "post", Table: "company", Hints: []string{"fk", "inner"}}}, uses("company:name")},
		{"a filter names a column", "select=id&status=eq.live&limit=5&offset=2", nil, uses("post:id", "post:status")},
		{"a filter on an alias is the aliased table's", "select=boss:company(name)&boss.name=eq.x",
			[]tablefeed.Embed{{Parent: "post", Table: "company"}}, uses("company:name", "company:name")},
		{"order terms", "select=id&order=created_at.desc.nullsfirst,company(name).asc&select=company(name)",
			[]tablefeed.Embed{{Parent: "post", Table: "company"}}, uses("post:id", "company:name", "post:created_at", "company:name")},
		{"a logical group", "select=id&or=(a.eq.1,and(b.gt.2,c.is.null))", nil, uses("post:id", "post:a", "post:b", "post:c")},
		{"an embedded name in a group", "select=company(name)&or=(company.name.eq.x,a.in.(1,2))",
			[]tablefeed.Embed{{Parent: "post", Table: "company"}}, uses("company:name", "company:name", "post:a")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := ReadOf("post", c.query)
			if !ok {
				t.Fatalf("ReadOf(%q) refused", c.query)
			}
			if !reflect.DeepEqual(got.Embeds, c.embeds) {
				t.Errorf("embeds = %+v, want %+v", got.Embeds, c.embeds)
			}
			if !sameUses(got.Columns, c.cols) {
				t.Errorf("columns = %v, want %v", got.Columns, c.cols)
			}
		})
	}
}

func TestReadOfRefusesNamesItCannotPlace(t *testing.T) {
	for _, q := range []string{
		"nope.name=eq.x",
		"select=id&or=a.eq.1",
		"select=id&or=(a)",
		`select=id&order=company(name)`,
		"select=id&bad-name=eq.1",
		"select=id&and=(x.eq.1",
	} {
		if got, ok := ReadOf("post", q); ok {
			t.Errorf("ReadOf(%q) = %+v, want it refused", q, got)
		}
	}
}

func uses(pairs ...string) []tablefeed.ColumnUse {
	var out []tablefeed.ColumnUse
	for _, p := range pairs {
		table, name, _ := strings.Cut(p, ":")
		out = append(out, tablefeed.ColumnUse{Table: table, Name: name})
	}
	return out
}

func sameUses(a, b []tablefeed.ColumnUse) bool {
	key := func(u []tablefeed.ColumnUse) []string {
		var out []string
		for _, x := range u {
			out = append(out, x.Table+":"+x.Name)
		}
		sort.Strings(out)
		return out
	}
	return reflect.DeepEqual(key(a), key(b))
}
