package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestANewConnectionHoldsNoSessionValues(t *testing.T) {
	s := migratedStore(t)
	c := putOne(t, s, "t1", "token-exchange", time.Now().Add(time.Hour))
	if c.SessionValues == nil || len(c.SessionValues) != 0 {
		t.Fatalf("a new connection holds %#v, want an empty map", c.SessionValues)
	}
}

func TestMergingSessionValuesKeepsTheOthersAndReplacesTheNamedOnes(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	putOne(t, s, "t1", "token-exchange", time.Now().Add(time.Hour))
	if err := s.MergeSessionValues(ctx, "acme", "t1", map[string]any{"account_id": "acct-42", "plan": "basic"}); err != nil {
		t.Fatal(err)
	}
	if err := s.MergeSessionValues(ctx, "acme", "t1", map[string]any{"plan": "pro", "seats": 7}); err != nil {
		t.Fatal(err)
	}
	got, err := s.SessionValues(ctx, "acme", "t1")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"account_id": "acct-42", "plan": "pro", "seats": json.Number("7")}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("values = %#v, want %#v", got, want)
	}
	row, err := s.GetConnection(ctx, "acme", "t1")
	if err != nil || !reflect.DeepEqual(row.SessionValues, want) {
		t.Errorf("the row carries %#v (%v)", row.SessionValues, err)
	}
}

func TestMergingNothingChangesNothingAndAMissingConnectionIsRefused(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	if err := s.MergeSessionValues(ctx, "acme", "ghost", nil); err != nil {
		t.Errorf("an empty merge should be a no-op: %v", err)
	}
	err := s.MergeSessionValues(ctx, "acme", "ghost", map[string]any{"account_id": "acct-42"})
	if !errors.Is(err, ErrNoConnection) {
		t.Errorf("want ErrNoConnection, got %v", err)
	}
	if err := s.MergeSessionValues(ctx, "acme", "ghost", map[string]any{"bad": func() {}}); err == nil {
		t.Error("a value that is not JSON was accepted")
	}
}

func TestATenantWithNoConnectionHasNoSessionValues(t *testing.T) {
	s := migratedStore(t)
	got, err := s.SessionValues(context.Background(), "acme", "ghost")
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("got %#v, %v", got, err)
	}
}

func TestALargeNumberKeepsEveryDigit(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	putOne(t, s, "t1", "token-exchange", time.Now().Add(time.Hour))
	if err := s.MergeSessionValues(ctx, "acme", "t1", map[string]any{"account_id": json.Number("9007199254740993")}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.SessionValues(ctx, "acme", "t1")
	if got["account_id"] != json.Number("9007199254740993") {
		t.Errorf("account_id = %#v", got["account_id"])
	}
}

func TestFindingConnectionsByValueComparesAsTextAndOnlyCountsActiveOnes(t *testing.T) {
	s := migratedStore(t)
	ctx := context.Background()
	for _, tenant := range []string{"t1", "t2", "t3", "t4"} {
		putOne(t, s, tenant, "token-exchange", time.Now().Add(time.Hour))
	}
	merge := func(tenant string, v any) {
		t.Helper()
		if err := s.MergeSessionValues(ctx, "acme", tenant, map[string]any{"account_id": v}); err != nil {
			t.Fatal(err)
		}
	}
	merge("t1", json.Number("42"))
	merge("t2", "42")
	merge("t3", "acct-7")
	merge("t4", "acct-9")
	lock, err := s.LockConnection(ctx, "acme", "t4", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.SetState(ctx, ConnectionNeedsReauth); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, value string
		want        []string
	}{
		{"account_id", "42", []string{"t1", "t2"}},
		{"account_id", "acct-7", []string{"t3"}},
		{"account_id", "acct-9", nil},
		{"account_id", "nope", nil},
		{"other", "42", nil},
	}
	for _, c := range cases {
		got, err := s.ActiveTenantsHolding(ctx, "acme", c.name, c.value)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s=%s: got %v (%v), want %v", c.name, c.value, got, err, c.want)
		}
	}
	if got, _ := s.ActiveTenantsHolding(ctx, "elsewhere", "account_id", "acct-7"); got != nil {
		t.Errorf("another integration's connections matched: %v", got)
	}
}

func TestADamagedSessionValuesColumnIsReportedNotHidden(t *testing.T) {
	if _, err := decodeSessionValues([]byte(`[1]`)); err == nil {
		t.Error("a column that is not an object was read")
	}
	got, err := decodeSessionValues(nil)
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("an empty column = %#v, %v", got, err)
	}
}

func TestSessionValueCallsReportAPoolThatIsGone(t *testing.T) {
	s := closedStore(t)
	ctx := context.Background()
	if _, err := s.SessionValues(ctx, "acme", "t1"); err == nil {
		t.Error("read on a closed pool succeeded")
	}
	if err := s.MergeSessionValues(ctx, "acme", "t1", map[string]any{"a": "b"}); err == nil {
		t.Error("merge on a closed pool succeeded")
	}
	if _, err := s.ActiveTenantsHolding(ctx, "acme", "a", "b"); err == nil {
		t.Error("find on a closed pool succeeded")
	}
}
