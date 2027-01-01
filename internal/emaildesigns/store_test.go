package emaildesigns

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
)

var ctx = context.Background()

func testStore(t *testing.T, check func(json.RawMessage) error, declared ...string) *Store {
	t.Helper()
	names := map[string]bool{}
	for _, n := range declared {
		names[n] = true
	}
	st, err := OpenStore(ctx, emailDB(t), Rules{Declared: func(n string) bool { return names[n] }, Check: check})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return st
}

func save(t *testing.T, st *Store, name string, base int, subject string) Version {
	t.Helper()
	v, err := st.SaveDraft(ctx, name, base, design(subject), "")
	if err != nil {
		t.Fatalf("SaveDraft(%s, %d): %v", name, base, err)
	}
	return v
}

func publish(t *testing.T, st *Store, name string, version int) Published {
	t.Helper()
	p, err := st.Publish(ctx, name, version, "")
	if err != nil {
		t.Fatalf("Publish(%s, %d): %v", name, version, err)
	}
	return p
}

func TestADraftIsNeverLive(t *testing.T) {
	st := testStore(t, nil, "confirmed")
	if _, err := st.Live(ctx, "confirmed"); !errors.Is(err, ErrNotPublished) {
		t.Fatalf("Live with nothing saved = %v, want not published", err)
	}
	save(t, st, "confirmed", 0, "first")
	if p, err := st.Live(ctx, "confirmed"); !errors.Is(err, ErrNotPublished) {
		t.Fatalf("Live with only a draft = %s, %v, want not published", p.Design, err)
	}
	publish(t, st, "confirmed", 0)
	save(t, st, "confirmed", 1, "second")
	p, err := st.Live(ctx, "confirmed")
	if err != nil || p.Version != 1 || subjectOf(t, p.Design) != "first" {
		t.Fatalf("Live after a newer draft = %+v %s, %v, want version 1", p, p.Design, err)
	}
}

func TestPublishTakesANamedVersionOrTheNewest(t *testing.T) {
	st := testStore(t, nil, "confirmed")
	if _, err := st.Publish(ctx, "confirmed", 0, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("publish with nothing saved = %v, want not found", err)
	}
	save(t, st, "confirmed", 0, "one")
	save(t, st, "confirmed", 1, "two")
	if p := publish(t, st, "confirmed", 0); p.Version != 2 || subjectOf(t, p.Design) != "two" {
		t.Fatalf("publish newest = %+v", p)
	}
	by := "22222222-2222-4222-8222-222222222222"
	p, err := st.Publish(ctx, "confirmed", 1, by)
	if err != nil || p.Version != 1 || p.PublishedBy == nil || *p.PublishedBy != by || p.PublishedAt.IsZero() {
		t.Fatalf("publish version 1 = %+v, %v", p, err)
	}
	if _, err := st.Publish(ctx, "confirmed", 9, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("publish a version that is not there = %v", err)
	}
}

func TestSavingFromAnOldVersionConflicts(t *testing.T) {
	st := testStore(t, nil, "confirmed")
	save(t, st, "confirmed", 0, "one")
	save(t, st, "confirmed", 1, "two")
	for _, base := range []int{0, 1, 3} {
		_, err := st.SaveDraft(ctx, "confirmed", base, design("late"), "")
		var conflict *ConflictError
		if !errors.As(err, &conflict) || conflict.Latest != 2 {
			t.Errorf("save from %d = %v, want a conflict naming 2", base, err)
		}
	}
}

func TestOnlyOneOfTwoRacingSavesWins(t *testing.T) {
	st := testStore(t, nil, "confirmed")
	for base := 0; base < 5; base++ {
		const racers = 8
		errs := make([]error, racers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, errs[i] = st.SaveDraft(ctx, "confirmed", base, design("race"), "")
			}()
		}
		close(start)
		wg.Wait()
		won := 0
		for _, err := range errs {
			var conflict *ConflictError
			switch {
			case err == nil:
				won++
			case !errors.As(err, &conflict) || conflict.Latest != base+1:
				t.Fatalf("round %d: %v, want a conflict", base, err)
			}
		}
		if won != 1 {
			t.Fatalf("round %d: %d saves won, want 1", base, won)
		}
	}
}

func TestRestoreMakesANewDraftAndDoesNotPublish(t *testing.T) {
	st := testStore(t, nil, "confirmed")
	save(t, st, "confirmed", 0, "one")
	save(t, st, "confirmed", 1, "two")
	publish(t, st, "confirmed", 2)
	v, err := st.Restore(ctx, "confirmed", 1, "")
	if err != nil || v.Version != 3 || v.RestoredFrom == nil || *v.RestoredFrom != 1 || subjectOf(t, v.Design) != "one" || v.Live {
		t.Fatalf("restore = %+v %s, %v", v, v.Design, err)
	}
	if p, err := st.Live(ctx, "confirmed"); err != nil || p.Version != 2 {
		t.Fatalf("live after restore = %+v, %v", p, err)
	}
	if _, err := st.Restore(ctx, "confirmed", 9, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restore a missing version = %v", err)
	}
}

func TestHistoryIsNewestFirstAndPaged(t *testing.T) {
	st := testStore(t, nil, "confirmed")
	for base := range 3 {
		save(t, st, "confirmed", base, "s")
	}
	publish(t, st, "confirmed", 2)
	first, err := st.History(ctx, "confirmed", 2, 0)
	if err != nil || len(first) != 2 || first[0].Version != 3 || first[1].Version != 2 || !first[1].Live || first[0].Live || first[0].Design != nil {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	rest, err := st.History(ctx, "confirmed", 2, 2)
	if err != nil || len(rest) != 1 || rest[0].Version != 1 {
		t.Fatalf("second page = %+v, %v", rest, err)
	}
}

func TestOnlyTheNewestVersionsAndTheLiveOneAreKept(t *testing.T) {
	st := testStore(t, nil, "confirmed", "other")
	save(t, st, "other", 0, "untouched")
	save(t, st, "confirmed", 0, "one")
	save(t, st, "confirmed", 1, "live")
	publish(t, st, "confirmed", 2)
	for base := 2; base < KeptVersions+5; base++ {
		save(t, st, "confirmed", base, "s")
	}
	all, err := st.History(ctx, "confirmed", 200, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != KeptVersions+1 || all[0].Version != KeptVersions+5 || all[KeptVersions-1].Version != 6 || all[KeptVersions].Version != 2 {
		t.Fatalf("%d versions kept, newest %d, last %d", len(all), all[0].Version, all[len(all)-1].Version)
	}
	if v, err := st.Version(ctx, "confirmed", 2); err != nil || subjectOf(t, v.Design) != "live" {
		t.Fatalf("the live version = %+v, %v", v, err)
	}
	if v, err := st.Version(ctx, "other", 1); err != nil || v.Version != 1 {
		t.Fatalf("another email's version = %+v, %v", v, err)
	}
}

func TestAnUndeclaredNameIsReadableButNotChangeable(t *testing.T) {
	declared := true
	st, err := OpenStore(ctx, emailDB(t), Rules{Declared: func(string) bool { return declared }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	save(t, st, "gone", 0, "kept")
	publish(t, st, "gone", 1)
	declared = false
	_, saveErr := st.SaveDraft(ctx, "gone", 1, design("x"), "")
	_, publishErr := st.Publish(ctx, "gone", 1, "")
	_, restoreErr := st.Restore(ctx, "gone", 1, "")
	for _, err := range []error{saveErr, publishErr, restoreErr} {
		if !errors.Is(err, ErrNotDeclared) {
			t.Errorf("changing an undeclared email = %v", err)
		}
	}
	if p, err := st.Live(ctx, "gone"); err != nil || p.Version != 1 {
		t.Errorf("the kept design = %+v, %v", p, err)
	}
	states, err := st.States(ctx)
	if err != nil || states["gone"].DraftVersion != 1 {
		t.Errorf("states = %+v, %v", states, err)
	}
}

func TestTheInjectedCheckGuardsSaveAndPublish(t *testing.T) {
	var refuse error
	st := testStore(t, func(json.RawMessage) error { return refuse }, "confirmed")
	save(t, st, "confirmed", 0, "fine")
	refuse = errors.New("no such filter")
	_, saveErr := st.SaveDraft(ctx, "confirmed", 1, design("x"), "")
	_, publishErr := st.Publish(ctx, "confirmed", 1, "")
	for _, err := range []error{saveErr, publishErr} {
		if !errors.Is(err, ErrInvalidDesign) || !strings.Contains(err.Error(), "no such filter") {
			t.Errorf("refused design = %v", err)
		}
	}
	if _, err := st.Live(ctx, "confirmed"); !errors.Is(err, ErrNotPublished) {
		t.Errorf("a refused publish went live: %v", err)
	}
}

func TestTextPostgresCannotStoreIsAnInvalidDesign(t *testing.T) {
	st := testStore(t, nil, "confirmed")
	raw := json.RawMessage(`{"subject":"a\u0000b","settings":{},"blocks":[]}`)
	if _, err := st.SaveDraft(ctx, "confirmed", 0, raw, ""); !errors.Is(err, ErrInvalidDesign) {
		t.Fatalf("a NUL character = %v, want an invalid design", err)
	}
}

func TestMigrationsRunTwiceAndOnTheGrantedLogin(t *testing.T) {
	dsn := emailDB(t)
	login, dsnFor := grantedLogin(t, dsn)
	execOn(t, dsn, "grant usage, create on schema email to "+login)
	for range 2 {
		st, err := OpenStore(ctx, dsnFor, Rules{Declared: func(string) bool { return true }})
		if err != nil {
			t.Fatal(err)
		}
		save(t, st, "confirmed"+login, latest(t, st, "confirmed"+login), "s")
		st.Close()
	}
}

func latest(t *testing.T, st *Store, name string) int {
	t.Helper()
	states, err := st.States(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return states[name].DraftVersion
}
