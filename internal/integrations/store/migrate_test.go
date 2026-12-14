package store

import "testing"

// F0 ships no table. The numbers below are reserved for the items that own them, so the runner
// must load whatever is there in order and tolerate none.
func TestTheMigrationSetLoadsInOrder(t *testing.T) {
	set, err := Migrations()
	if err != nil {
		t.Fatal(err)
	}
	if set.Schema != "integrations" {
		t.Errorf("schema = %q", set.Schema)
	}
	list, err := set.Load()
	if err != nil {
		t.Fatalf("the embedded migrations do not load: %v", err)
	}
	for i, m := range list {
		if m.Version < 2 {
			t.Errorf("%04d_%s uses a reserved number", m.Version, m.Name)
		}
		if i > 0 && list[i-1].Version >= m.Version {
			t.Errorf("migrations out of order at %d", i)
		}
	}
}
