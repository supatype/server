package spec

import (
	"strings"
	"testing"
)

// shapedSource is a source with one child, "order_items", and a shape on each of its three reads.
func shapedSource(child ShapeChild, table string) Source {
	sh := func() *ShapeSpec {
		return &ShapeSpec{ID: "gid", Children: map[string]ShapeChild{table: child}}
	}
	src := firstCopySource(func(l *Listing) { l.Shape = sh() })
	src.Children = []Child{{
		Path: "items", Table: "order_items", ParentColumn: "order_id", ID: "id",
		Columns: ChildColumns{ID: "external_id"}, Map: map[string]string{"sku": "sku", "qty": "qty"},
	}}
	src.Refetch = &Refetch{Request: RequestSpec{Method: "GET", Path: "/o/{id}"}, At: "order", Shape: sh()}
	src.Changes = &Changes{
		Style: ChangesUpdatedSince, Cursor: "updated", Request: src.FirstCopy.Request,
		Items: src.FirstCopy.Items, Page: src.FirstCopy.Page, Shape: sh(),
	}
	return src
}

func TestAShapeChildForAnExistingChildValidates(t *testing.T) {
	child := ShapeChild{Path: "lines.nodes", ID: "node.id|tail", Map: map[string]string{"sku": "node.sku", "qty": "quantity"}}
	if err := shapedSource(child, "order_items").Validate("orders"); err != nil {
		t.Errorf("err = %v", err)
	}
	if err := shapedSource(ShapeChild{Path: "lines"}, "order_items").Validate("orders"); err != nil {
		t.Errorf("a shape child with only a path: %v", err)
	}
}

func TestAShapeChildThatCannotWorkIsRefused(t *testing.T) {
	cases := map[string]struct {
		table string
		child ShapeChild
		want  string
	}{
		"not a child":     {"lines", ShapeChild{Path: "lines"}, `"lines" is not a child of the source`},
		"no path":         {"order_items", ShapeChild{ID: "id"}, "path is empty"},
		"unmapped column": {"order_items", ShapeChild{Path: "lines", Map: map[string]string{"colour": "c"}}, `"colour" is not a column the child maps`},
		"empty map path":  {"order_items", ShapeChild{Path: "lines", Map: map[string]string{"sku": ""}}, `"sku" is not a column the child maps, or has no path`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := shapedSource(tc.child, tc.table).Validate("orders")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "refetch.shape") {
				t.Errorf("err = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}

func TestEachShapeIsCheckedForItsChildren(t *testing.T) {
	bad := &ShapeSpec{Children: map[string]ShapeChild{"nope": {Path: "x"}}}
	for _, where := range []string{"refetch.shape", "firstCopy.shape", "changes.shape"} {
		src := shapedSource(ShapeChild{Path: "lines"}, "order_items")
		switch where {
		case "refetch.shape":
			src.Refetch.Shape = bad
		case "firstCopy.shape":
			src.FirstCopy.Shape = bad
		default:
			src.Changes.Shape = bad
		}
		err := src.Validate("orders")
		if err == nil || !strings.HasPrefix(err.Error(), where) {
			t.Errorf("%s: err = %v", where, err)
		}
	}
}

func TestCloningASourceCopiesTheShapeChildren(t *testing.T) {
	src := shapedSource(ShapeChild{Path: "lines", Map: map[string]string{"sku": "s"}}, "order_items")
	c := src.Clone()
	c.Refetch.Shape.Children["order_items"].Map["sku"] = "changed"
	c.FirstCopy.Shape.Children["x"] = ShapeChild{}
	if src.Refetch.Shape.Children["order_items"].Map["sku"] != "s" || len(src.FirstCopy.Shape.Children) != 1 {
		t.Errorf("the clone shares shape children with the source")
	}
}
