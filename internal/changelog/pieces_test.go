package changelog

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/supatype/server/internal/modelhooks"
)

// withRowsPerCall is the test builder with afterChange set to n rows a call.
func withRowsPerCall(n int) builder {
	b := testBuilder("")
	b.hooks["posts"][modelhooks.EventAfterChange] = modelhooks.HookConfigEntry{Function: "index-post", RowsPerCall: n}
	return b
}

// checkPieces fails unless the calls number themselves 1 to n and hold every row once, in order. It
// returns how many rows each holds.
func checkPieces(t *testing.T, ds []Delivery, rows int) []int {
	t.Helper()
	var sizes []int
	next := 1
	for i, d := range ds {
		p := decodeSent(t, d)
		if p.Part != (part{Number: i + 1, Total: len(ds), Last: i == len(ds)-1}) {
			t.Fatalf("call %d of %d says it is %+v", i+1, len(ds), p.Part)
		}
		if len(ds) > 1 && !strings.HasSuffix(d.DeliveryID, fmt.Sprintf(":insert:%d-%d", next, next+len(p.Rows)-1)) {
			t.Fatalf("call %d starts at row %d with %d rows, but its id is %q", i+1, next, len(p.Rows), d.DeliveryID)
		}
		if p.SaveID != "0/10:public.posts:insert" {
			t.Fatalf("call %d names its save %q", i+1, p.SaveID)
		}
		for _, r := range p.Rows {
			if string(r["id"]) != fmt.Sprint(next) {
				t.Fatalf("row %d is out of order: %s", next, r["id"])
			}
			next++
		}
		sizes = append(sizes, len(p.Rows))
	}
	if next-1 != rows {
		t.Fatalf("%d rows sent, want %d", next-1, rows)
	}
	return sizes
}

func TestASaveIsCutAtTheHooksRowsPerCall(t *testing.T) {
	cases := []struct {
		setting, rows int
		want          string
	}{
		{0, 1, "[1]"}, {0, 100, "[100]"}, {0, 101, "[100 1]"}, {0, 250, "[100 100 50]"},
		{1, 3, "[1 1 1]"}, {250, 600, "[250 250 100]"}, {1000, 1000, "[1000]"},
		// The push refuses these, and a manifest written by hand must not get past the limit either.
		{5000, 1001, "[1000 1]"}, {-4, 101, "[100 1]"},
	}
	for _, c := range cases {
		ds := deliveriesOf(t, withRowsPerCall(c.setting), batchOf(t, stubTxn{lsn: "0/10", changes: inserts(c.rows, 10)}), nil)
		if got := fmt.Sprint(checkPieces(t, ds, c.rows)); got != c.want {
			t.Errorf("%d rows at %d a call: %s, want %s", c.rows, c.setting, got, c.want)
		}
	}
}

func TestASaveOfOneCallKeepsItsID(t *testing.T) {
	ds := deliveriesOf(t, withRowsPerCall(0), batchOf(t, stubTxn{lsn: "0/10", changes: inserts(100, 10)}), nil)
	if len(ds) != 1 || ds[0].DeliveryID != "0/10:public.posts:insert" {
		t.Fatalf("%d calls, id %q", len(ds), ds[0].DeliveryID)
	}
}

func TestEveryCallOfManyRowsFitsInADeadLetter(t *testing.T) {
	ds := deliveriesOf(t, withRowsPerCall(1000), batchOf(t, stubTxn{lsn: "0/10", changes: inserts(1000, 5000)}), nil)
	checkPieces(t, ds, 1000)
	if len(ds) != 5 {
		t.Errorf("about 5 MB should be 5 calls, got %d", len(ds))
	}
	for _, d := range ds {
		if newDeadLetter(d, 5, "down").PayloadDropped {
			t.Fatalf("%d bytes is too large to keep and replay", len(d.Body))
		}
	}
}

func TestARowLargerThanACallGoesAlone(t *testing.T) {
	big := inserts(3, 10)
	big[1].Row["title"] = json.RawMessage(`"` + strings.Repeat("x", 2<<20) + `"`)
	ds := deliveriesOf(t, withRowsPerCall(0), batchOf(t, stubTxn{lsn: "0/10", changes: big}), nil)
	if got := fmt.Sprint(checkPieces(t, ds, 3)); got != "[1 1 1]" {
		t.Fatalf("calls hold %s rows", got)
	}
}

// growingRenderer makes every row larger than it was read, as a composite written out as JSON is.
type growingRenderer struct{}

func (growingRenderer) render(_ context.Context, _, _ string, rows []map[string]json.RawMessage) ([]map[string]json.RawMessage, error) {
	for _, r := range rows {
		r["extra"] = json.RawMessage(`"` + strings.Repeat("y", 40_000) + `"`)
	}
	return rows, nil
}

func TestRowsThatGrowWhenRenderedAreCutAgain(t *testing.T) {
	ds := deliveriesOf(t, withRowsPerCall(0), batchOf(t, stubTxn{lsn: "0/10", changes: inserts(100, 10)}), growingRenderer{})
	checkPieces(t, ds, 100)
	if len(ds) != 4 {
		t.Errorf("about 4 MB rendered should be 4 calls, got %d", len(ds))
	}
	for _, d := range ds {
		if len(d.Body) > MaxStoredPayload {
			t.Fatalf("a call of %d bytes", len(d.Body))
		}
	}
}

func TestUpdatesKeepRowsAndOldTogetherAcrossCalls(t *testing.T) {
	changes := inserts(250, 10)
	for i := range changes {
		changes[i].Op = "update"
		changes[i].Old = map[string]json.RawMessage{"id": changes[i].Row["id"]}
	}
	seen := 0
	for _, d := range deliveriesOf(t, withRowsPerCall(0), batchOf(t, stubTxn{lsn: "0/10", changes: changes}), nil) {
		p := decodeSent(t, d)
		if len(p.Rows) != len(p.Old) {
			t.Fatalf("%d rows and %d old", len(p.Rows), len(p.Old))
		}
		for i := range p.Rows {
			if string(p.Rows[i]["id"]) != string(p.Old[i]["id"]) {
				t.Fatalf("old[%d] is not rows[%d] as it was", i, i)
			}
			seen++
		}
	}
	if seen != 250 {
		t.Fatalf("%d of 250 rows", seen)
	}
}

func TestDeletesAreCutToo(t *testing.T) {
	changes := inserts(150, 10)
	for i := range changes {
		changes[i].Op, changes[i].Old, changes[i].Row = "delete", changes[i].Row, nil
	}
	ds := deliveriesOf(t, testBuilder(""), batchOf(t, stubTxn{lsn: "0/10", changes: changes}), nil)
	if len(ds) != 2 || ds[1].DeliveryID != "0/10:public.posts:delete:101-150" {
		t.Fatalf("%d calls: %+v", len(ds), ds)
	}
	if p := decodeSent(t, ds[1]); p.Rows != nil || len(p.Old) != 50 || string(ds[1].RowKeys[:10]) != `[{"id":101` {
		t.Fatalf("second call: %d old, keys %s", len(p.Old), ds[1].RowKeys)
	}
}
