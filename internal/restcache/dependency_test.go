package restcache

import (
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/restcache/invalidationtest"
)

func TestDependencyPartSaysWhyAnAnswerCannotBeKeyed(t *testing.T) {
	for _, c := range []struct {
		name       string
		inv        Invalidation
		target     string
		header     map[string]string
		table      string
		wantPart   string
		wantReason string
	}{
		{"no invalidation configured", nil, "/company", nil, "company", "", ReasonInvalidationUnconfigured},
		{"a path naming no table", invalidationtest.Static{}, "/rpc/f", nil, "", "", ReasonSelectNotCacheable},
		{"a read profile that is not the key's schema", invalidationtest.Static{}, "/company", map[string]string{"Accept-Profile": "other"}, "company", "", ReasonProfileMismatch},
		{"a write profile that is not the key's schema", invalidationtest.Static{}, "/company", map[string]string{"Content-Profile": "other"}, "company", "", ReasonProfileMismatch},
		{"a select that cannot be read", invalidationtest.Static{}, "/company?select=company(", nil, "company", "", ReasonSelectNotCacheable},
		{"a profile that is the key's schema", invalidationtest.Static{}, "/company", map[string]string{"Accept-Profile": " public "}, "company", "static", ""},
		{"the invalidation's own refusal", invalidationtest.Down{Reason: ReasonInvalidationFeedDown}, "/company", nil, "company", "", ReasonInvalidationFeedDown},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", c.target, nil)
			for k, v := range c.header {
				req.Header.Set(k, v)
			}
			part, reason := Deps{Invalidation: c.inv}.dependencyPart(req, "public", c.table)
			if part != c.wantPart || reason != c.wantReason {
				t.Errorf("got (%q, %q), want (%q, %q)", part, reason, c.wantPart, c.wantReason)
			}
		})
	}
}

// What the cache asks the invalidation is the read the request makes, embeds and column names included.
func TestDependencyPartAsksWhatTheRequestReads(t *testing.T) {
	rec := &invalidationtest.Recording{Part: "p"}
	req := httptest.NewRequest("GET", "/job_post?select=id,company(name)&company.name=eq.x", nil)
	if part, reason := (Deps{Invalidation: rec}).dependencyPart(req, "public", "job_post"); part != "p" || reason != "" {
		t.Fatalf("got (%q, %q)", part, reason)
	}
	if rec.Schema != "public" || rec.Read.Table != "job_post" {
		t.Errorf("asked about %q %+v", rec.Schema, rec.Read)
	}
	if len(rec.Read.Embeds) != 1 || rec.Read.Embeds[0].Parent != "job_post" || rec.Read.Embeds[0].Table != "company" {
		t.Errorf("embeds = %+v, want company under job_post", rec.Read.Embeds)
	}
}

// ReadOf refuses a request it cannot read in full, whichever part of it is the unreadable one.
func TestReadOfRefusesWhateverItCannotReadInFull(t *testing.T) {
	for _, q := range []string{
		"select=company(",                     // the select
		"select=id&%zz=1",                     // the query string
		"select=price.sum()x",                 // text after an aggregate
		"select=my-column",                    // a column that is not an identifier
		"select=id&order=a%22b",               // a quote in an order list
		"select=id&order=bad-name.desc",       // an order term that is not a column
		`select=id&or=(a.eq."x)`,              // a quote in a logical group
		"select=a(b(c(d(e(f(g(h(i(*)))))))))", // deeper than an embed may nest
	} {
		if got, ok := ReadOf("post", q); ok {
			t.Errorf("ReadOf(%q) = %+v, want it refused", q, got)
		}
	}
}

// An embed named by its table is found even when the select gave it an alias.
func TestAnAliasedEmbedIsStillFoundByItsTable(t *testing.T) {
	got, ok := ReadOf("post", "select=id,boss:company(name)&company.name=eq.x&order=company(name).desc")
	if !ok {
		t.Fatal("refused")
	}
	if !sameUses(got.Columns, uses("post:id", "company:name", "company:name", "company:name")) {
		t.Errorf("columns = %+v, want the embed's own name used three times", got.Columns)
	}
}

// The guards below cannot be reached through ReadOf, which splits a list before it reads an item: they
// are what keeps a slice from panicking should a caller ever hand over an item that is not balanced.
func TestTheParsersRefuseAnUnbalancedItemTheirCallersNeverPass(t *testing.T) {
	if collectItem("company(name", 0, &node{}) {
		t.Error("collectItem read an item whose bracket never closes")
	}
	if _, ok := embeddedOrderTerm(&node{children: []*node{{table: "company"}}}, "company(name", 7); ok {
		t.Error("embeddedOrderTerm read a term whose bracket never closes")
	}
}
