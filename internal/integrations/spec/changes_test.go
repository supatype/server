package spec

import (
	"strings"
	"testing"
)

func changesSource(mut func(*Changes)) Source {
	ch := &Changes{
		Style:   ChangesUpdatedSince,
		Request: RequestSpec{Method: "POST", Path: "/graphql", GraphQL: "query { orders { nodes { id } } }"},
		Items:   "data.orders.nodes",
		Page:    PageSpec{Style: PageGraphQLCursor, PageInfo: "data.orders.pageInfo", Variable: "after"},
		Cursor:  "updated_at",
	}
	if mut != nil {
		mut(ch)
	}
	return Source{
		Model: "Order", Integration: "acme", ID: "id", Map: map[string]string{"total": "total"},
		Columns: SourceColumns{ID: "external_id"}, Changes: ch,
	}
}

func TestAChangesBlockValidates(t *testing.T) {
	if err := changesSource(nil).Validate("orders"); err != nil {
		t.Errorf("updated-since: %v", err)
	}
	event := changesSource(func(c *Changes) { c.Style, c.Cursor, c.WindowSeconds = ChangesEventList, "", 3600 })
	if err := event.Validate("orders"); err != nil {
		t.Errorf("event-list: %v", err)
	}
	if err := (Source{Model: "Order", Integration: "acme", ID: "id", Map: map[string]string{"a": "a"}, Columns: SourceColumns{ID: "x"}}).Validate("orders"); err != nil {
		t.Errorf("a source with no changes: %v", err)
	}
}

func TestAChangesBlockThatCannotRunIsRefused(t *testing.T) {
	cases := map[string]struct {
		mut  func(*Changes)
		want string
	}{
		"unknown style": {func(c *Changes) { c.Style = "poll" }, `unknown style "poll"`},
		"no cursor":     {func(c *Changes) { c.Cursor = "" }, "changes.cursor"},
		"no window":     {func(c *Changes) { c.Style, c.WindowSeconds = ChangesEventList, 0 }, "changes.windowSeconds"},
		"no items":      {func(c *Changes) { c.Items = "" }, "changes.items"},
		"no page info":  {func(c *Changes) { c.Page.PageInfo = "" }, "pageInfo and variable"},
		"single style":  {func(c *Changes) { c.Page = PageSpec{Style: PageSingle} }, "single is only available for a first copy"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := changesSource(tc.mut).Validate("orders")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}

func TestAChangesBlockReadsLikeAListing(t *testing.T) {
	ch := changesSource(func(c *Changes) { c.Shape = &ShapeSpec{ID: "node.id"} }).Changes
	lst := ch.Listing()
	if lst.Items != ch.Items || lst.Page != ch.Page || lst.Request.Path != ch.Request.Path || lst.Shape != ch.Shape {
		t.Errorf("listing = %+v", lst)
	}
}
