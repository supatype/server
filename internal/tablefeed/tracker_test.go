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
	tr.policies.snap.Store(closeOver(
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
	before, reason := tr.Dependencies("public", []string{"plain"})
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	tr.feed.Message(msg("postgres", "e1", 2, 1000, false, "public.company"))
	if after, _ := tr.Dependencies("public", []string{"plain"}); after != before {
		t.Error("a write to company moved an answer that does not read it")
	}
	if after, _ := tr.Dependencies("public", []string{"company"}); after == before {
		t.Error("the part ignores the table")
	}
}

func TestAnAnswerAlsoDependsOnTheTablesItsPolicyReads(t *testing.T) {
	tr := liveTracker(t)
	before, _ := tr.Dependencies("public", []string{"job_post"})
	tr.feed.Message(msg("postgres", "e1", 2, 1000, false, "public.company"))
	if after, _ := tr.Dependencies("public", []string{"job_post"}); after == before {
		t.Error("a write to a table job_post's policy reads left its answer standing")
	}
}

func TestAnEmbeddedTableIsPartOfTheAnswer(t *testing.T) {
	tr := liveTracker(t)
	before, _ := tr.Dependencies("public", []string{"plain", "company"})
	tr.feed.Message(msg("postgres", "e1", 2, 1000, false, "public.company"))
	if after, _ := tr.Dependencies("public", []string{"plain", "company"}); after == before {
		t.Error("a write to the embedded table left the answer standing")
	}
}

func TestAPolicyCallingAnUnvettedFunctionDependsOnEverything(t *testing.T) {
	tr := liveTracker(t)
	before, _ := tr.Dependencies("public", []string{"secret"})
	if !strings.Contains(before, "*=") {
		t.Fatalf("part = %q, want the everything form", before)
	}
	tr.feed.Message(msg("postgres", "e1", 2, 1000, false, "public.unrelated"))
	if after, _ := tr.Dependencies("public", []string{"secret"}); after == before {
		t.Error("a write somewhere did not clear an answer that may depend on anything")
	}
}

func TestADownFeedBypasses(t *testing.T) {
	tr := NewTracker("postgres")
	tr.policies.snap.Store(closeOver(map[string]bool{"public.plain": true}, nil, nil))
	if part, reason := tr.Dependencies("public", []string{"plain"}); part != "" || reason != ReasonFeedDown {
		t.Errorf("got %q, %q; want the feed-down reason", part, reason)
	}
}

func TestATableTheServerHasNoRecordOfBypasses(t *testing.T) {
	tr := liveTracker(t)
	for _, tables := range [][]string{{"nope"}, {"plain", "nope"}} {
		if part, reason := tr.Dependencies("public", tables); part != "" || reason != ReasonUnknownTable {
			t.Errorf("%v: got %q, %q; want the unknown-table reason", tables, part, reason)
		}
	}
	if _, reason := tr.Dependencies("other", []string{"plain"}); reason != ReasonUnknownTable {
		t.Errorf("a table in another schema was accepted: %q", reason)
	}
}

func TestBeforeThePoliciesAreReadNothingIsKnown(t *testing.T) {
	tr := NewTracker("postgres")
	tr.feed.Subscribed()
	tr.feed.Message(msg("postgres", "e1", 1, 1000, false))
	if _, reason := tr.Dependencies("public", []string{"plain"}); reason != ReasonUnknownTable {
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
	s := closeOver(known, direct, nil)
	if got := strings.Join(s.reads["public.a"], ","); got != "public.b,public.c" {
		t.Errorf("a reads %q, want b and c", got)
	}
	// d depends on nothing; a table that reaches an unvetted one depends on everything.
	if len(s.reads["public.d"]) != 0 {
		t.Errorf("d reads %v", s.reads["public.d"])
	}
	s = closeOver(known, direct, map[string]bool{"public.c": true})
	if !s.everything["public.a"] || !s.everything["public.b"] || s.everything["public.d"] {
		t.Errorf("everything = %v, want a, b and c but not d", s.everything)
	}
}
