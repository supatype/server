package spec

import (
	"strings"
	"testing"
)

func firstCopySource(mut func(*Listing)) Source {
	l := &Listing{
		Request: RequestSpec{Method: "POST", Path: "/graphql", GraphQL: "query { orders { nodes { id } } }"},
		Items:   "data.orders.nodes",
		Page:    PageSpec{Style: PageGraphQLCursor, PageInfo: "data.orders.pageInfo", Variable: "after"},
	}
	if mut != nil {
		mut(l)
	}
	return Source{
		Model: "Order", Integration: "acme", ID: "id", Map: map[string]string{"total": "total"},
		Columns: SourceColumns{ID: "external_id"}, FirstCopy: l,
	}
}

func TestAFirstCopyWithAKnownPageStyleValidates(t *testing.T) {
	for _, page := range []PageSpec{
		{Style: PageGraphQLCursor, PageInfo: "data.page", Variable: "after"},
		{Style: PageIDCursor, Param: "after"},
		{Style: PageLinkHeader},
		{Style: PageSingle},
	} {
		src := firstCopySource(func(l *Listing) { l.Page = page })
		if err := src.Validate("orders"); err != nil {
			t.Errorf("%s: %v", page.Style, err)
		}
	}
	if err := firstCopySource(nil).Validate("orders"); err != nil {
		t.Errorf("the plain case: %v", err)
	}
}

func TestAFirstCopyThatCannotRunIsRefused(t *testing.T) {
	cases := map[string]struct {
		mut  func(*Listing)
		want string
	}{
		"unknown style":    {func(l *Listing) { l.Page.Style = "offset" }, `unknown style "offset"`},
		"no style":         {func(l *Listing) { l.Page = PageSpec{} }, "unknown style"},
		"no request":       {func(l *Listing) { l.Request = RequestSpec{Method: "POST"} }, "path or a graphql query"},
		"no items":         {func(l *Listing) { l.Items = "" }, "firstCopy.items"},
		"no page info":     {func(l *Listing) { l.Page.PageInfo = "" }, "pageInfo and variable"},
		"no cursor target": {func(l *Listing) { l.Page.Variable = "" }, "pageInfo and variable"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := firstCopySource(tc.mut).Validate("orders")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "firstCopy") {
				t.Errorf("err = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}

func TestASourceWithABadFirstCopyIsLeftOutOfTheSet(t *testing.T) {
	bad := firstCopySource(func(l *Listing) { l.Page.Style = "offset" })
	set, errs := FromManifest(
		map[string]Integration{"acme": {Name: "acme"}},
		map[string]Source{"orders": bad}, nil)
	if len(errs) != 1 || len(set.Sources) != 0 {
		t.Errorf("errs = %v, sources = %v", errs, set.Sources)
	}
}
