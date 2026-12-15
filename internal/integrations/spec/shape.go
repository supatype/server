package spec

import (
	"fmt"
	"maps"
	"slices"
)

// validateShapes checks the child entries of every shape a source declares: the refetch's, the first
// copy's and the changes block's.
func (s Source) validateShapes() error {
	shapes := []struct {
		where string
		shape *ShapeSpec
	}{{"refetch.shape", nil}, {"firstCopy.shape", nil}, {"changes.shape", nil}}
	if s.Refetch != nil {
		shapes[0].shape = s.Refetch.Shape
	}
	if s.FirstCopy != nil {
		shapes[1].shape = s.FirstCopy.Shape
	}
	if s.Changes != nil {
		shapes[2].shape = s.Changes.Shape
	}
	for _, sh := range shapes {
		if err := s.validateShapeChildren(sh.where, sh.shape); err != nil {
			return err
		}
	}
	return nil
}

// validateShapeChildren refuses a shape child that names no child of the source, has no path, or maps
// a column the child does not already map.
func (s Source) validateShapeChildren(where string, sh *ShapeSpec) error {
	if sh == nil {
		return nil
	}
	for _, table := range slices.Sorted(maps.Keys(sh.Children)) {
		child, ok := s.childFor(table)
		if !ok {
			return fmt.Errorf("%s.children: %q is not a child of the source", where, table)
		}
		sc := sh.Children[table]
		if sc.Path == "" {
			return fmt.Errorf("%s.children[%q].path is empty", where, table)
		}
		for _, col := range slices.Sorted(maps.Keys(sc.Map)) {
			if _, mapped := child.Map[col]; !mapped || sc.Map[col] == "" {
				return fmt.Errorf("%s.children[%q].map: %q is not a column the child maps, or has no path", where, table, col)
			}
		}
	}
	return nil
}

func (s Source) childFor(table string) (Child, bool) {
	for _, c := range s.Children {
		if c.Table == table {
			return c, true
		}
	}
	return Child{}, false
}
