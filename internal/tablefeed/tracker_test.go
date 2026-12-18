package tablefeed

import (
	"strings"
	"testing"
)

// liveTracker has a live feed and a policy picture saying: company and job_post are tables, job_post's
// policy reads company, secret's policy calls a function nobody vetted.
func liveTracker(t *testing.T) *Tracker {
	t.Helper()
	tr := NewTracker("postgres")
	tr.policies.snap.Store(testSnapshot(
		map[string]bool{"public.company": true, "public.job_post": true, "public.secret": true, "public.plain": true},
		map[string]map[string]bool{"public.job_post": {"public.company": true}},
		map[string]bool{"public.secret": true},
	))
	tr.feed.Subscribed()
	tr.feed.Message(msg("postgres", "e1", 1, 1000, false))
	return tr
}

func TestAnAnswerDependsOnTheTablesItReads(t *testing.T) {
	tr := liveTracker(t)
	before, reason := tr.Dependencies("public", rd("plain"))
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	tr.feed.Message(msg("postgres", "e1", 2, 1000, false, "public.company"))
	if after, _ := tr.Dependencies("public", rd("plain")); after != before {
		t.Error("a write to company moved an answer that does not read it")
	}
	if after, _ := tr.Dependencies("public", rd("company")); after == before {
		t.Error("the part ignores the table")
	}
}

func TestAnAnswerAlsoDependsOnTheTablesItsPolicyReads(t *testing.T) {
	tr := liveTracker(t)
	before, _ := tr.Dependencies("public", rd("job_post"))
	tr.feed.Message(msg("postgres", "e1", 2, 1000, false, "public.company"))
	if after, _ := tr.Dependencies("public", rd("job_post")); after == before {
		t.Error("a write to a table job_post's policy reads left its answer standing")
	}
}

func TestAnEmbeddedTableIsPartOfTheAnswer(t *testing.T) {
	tr := liveTracker(t)
	before, _ := tr.Dependencies("public", rd("plain", "company"))
	tr.feed.Message(msg("postgres", "e1", 2, 1000, false, "public.company"))
	if after, _ := tr.Dependencies("public", rd("plain", "company")); after == before {
		t.Error("a write to the embedded table left the answer standing")
	}
}

func TestAPolicyCallingAnUnvettedFunctionDependsOnEverything(t *testing.T) {
	tr := liveTracker(t)
	before, _ := tr.Dependencies("public", rd("secret"))
	if !strings.Contains(before, "*=") {
		t.Fatalf("part = %q, want the everything form", before)
	}
	tr.feed.Message(msg("postgres", "e1", 2, 1000, false, "public.unrelated"))
	if after, _ := tr.Dependencies("public", rd("secret")); after == before {
		t.Error("a write somewhere did not clear an answer that may depend on anything")
	}
}

func TestADownFeedBypasses(t *testing.T) {
	tr := NewTracker("postgres")
	tr.policies.snap.Store(testSnapshot(map[string]bool{"public.plain": true}, nil, nil))
	if part, reason := tr.Dependencies("public", rd("plain")); part != "" || reason != ReasonFeedDown {
		t.Errorf("got %q, %q; want the feed-down reason", part, reason)
	}
}

func TestATableTheServerHasNoRecordOfBypasses(t *testing.T) {
	tr := liveTracker(t)
	for _, tables := range [][]string{{"nope"}, {"plain", "nope"}} {
		if part, reason := tr.Dependencies("public", rd(tables...)); part != "" || reason != ReasonUnknownTable {
			t.Errorf("%v: got %q, %q; want the unknown-table reason", tables, part, reason)
		}
	}
	if _, reason := tr.Dependencies("other", rd("plain")); reason != ReasonUnknownTable {
		t.Errorf("a table in another schema was accepted: %q", reason)
	}
}

func TestBeforeThePoliciesAreReadNothingIsKnown(t *testing.T) {
	tr := NewTracker("postgres")
	tr.feed.Subscribed()
	tr.feed.Message(msg("postgres", "e1", 1, 1000, false))
	if _, reason := tr.Dependencies("public", rd("plain")); reason != ReasonUnknownTable {
		t.Errorf("reason = %q, want unknown table", reason)
	}
}

func TestPolicyDependenciesAreFollowedThroughTheirOwnPolicies(t *testing.T) {
	known := map[string]bool{"public.a": true, "public.b": true, "public.c": true, "public.d": true}
	direct := map[string]map[string]bool{
		"public.a": {"public.b": true},
		"public.b": {"public.c": true},
		"public.c": {"public.a": true}, // a cycle must end
	}
	reads, everything := closeOver(known, direct, nil)
	s := &snapshot{reads: reads, everything: everything}
	if got := strings.Join(s.reads["public.a"], ","); got != "public.b,public.c" {
		t.Errorf("a reads %q, want b and c", got)
	}
	// d depends on nothing; a table that reaches an unvetted one depends on everything.
	if len(s.reads["public.d"]) != 0 {
		t.Errorf("d reads %v", s.reads["public.d"])
	}
	reads, everything = closeOver(known, direct, map[string]bool{"public.c": true})
	s = &snapshot{reads: reads, everything: everything}
	if !s.everything["public.a"] || !s.everything["public.b"] || s.everything["public.d"] {
		t.Errorf("everything = %v, want a, b and c but not d", s.everything)
	}
}

// testSnapshot is a catalogue in which every table has an id column and the tables are related by the
// foreign keys of the fixture: job_post to company, plain to company.
func testSnapshot(known map[string]bool, direct map[string]map[string]bool, everything map[string]bool) *snapshot {
	reads, all := closeOver(known, direct, everything)
	cols := map[string]map[string]bool{}
	for t := range known {
		cols[t] = map[string]bool{"id": true, "name": true}
	}
	related := map[string]map[string]bool{}
	for _, pair := range [][2]string{{"public.job_post", "public.company"}, {"public.plain", "public.company"}} {
		addPair(related, pair[0], pair[1])
		addPair(related, pair[1], pair[0])
	}
	return &snapshot{known: known, columns: cols, related: related, reads: reads, everything: all}
}

// rd is a read of the first table that embeds the rest.
func rd(tables ...string) Read {
	r := Read{Table: tables[0]}
	for _, t := range tables[1:] {
		r.Embeds = append(r.Embeds, Embed{Parent: tables[0], Table: t})
	}
	return r
}

func TestAnEmbedWithNoDirectForeignKeyBypasses(t *testing.T) {
	tr := liveTracker(t)
	if _, reason := tr.Dependencies("public", rd("job_post", "plain")); reason != ReasonUnresolvedRelationship {
		t.Errorf("reason = %q, want the unresolved-relationship reason", reason)
	}
	hinted := Read{Table: "plain", Embeds: []Embed{{Parent: "plain", Table: "company", Hints: []string{"job_post"}}}}
	if _, reason := tr.Dependencies("public", hinted); reason != ReasonUnresolvedRelationship {
		t.Errorf("a hint naming another table: reason = %q, want the unresolved-relationship reason", reason)
	}
	inner := Read{Table: "plain", Embeds: []Embed{{Parent: "plain", Table: "company", Hints: []string{"inner"}}}}
	if _, reason := tr.Dependencies("public", inner); reason != "" {
		t.Errorf("a join hint was refused: %q", reason)
	}
}

func TestANameThatIsNotAColumnBypasses(t *testing.T) {
	tr := liveTracker(t)
	r := Read{Table: "plain", Columns: []ColumnUse{{Table: "plain", Name: "id"}, {Table: "plain", Name: "full_name"}}}
	if _, reason := tr.Dependencies("public", r); reason != ReasonUnknownColumn {
		t.Errorf("reason = %q, want the unknown-column reason", reason)
	}
	r.Columns = r.Columns[:1]
	if _, reason := tr.Dependencies("public", r); reason != "" {
		t.Errorf("a real column was refused: %q", reason)
	}
}
