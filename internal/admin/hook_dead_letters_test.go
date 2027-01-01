package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/changelog"
	"github.com/supatype/server/internal/config"
	"github.com/supatype/server/internal/data/keyspace/keyspacetest"
	"github.com/supatype/server/internal/modelhooks"
	"github.com/supatype/server/internal/restcache"
)

// letterStore is a store holding a fixed list, which it never changes except to delete.
type letterStore struct {
	letters  []changelog.DeadLetter
	lastList changelog.ListFilter
	// err, when set, is what List, Select and Delete fail with.
	err error
}

func (s *letterStore) Save(context.Context, changelog.DeadLetter) error { return nil }

func (s *letterStore) List(_ context.Context, f changelog.ListFilter) ([]changelog.DeadLetter, error) {
	s.lastList = f
	return s.letters, s.err
}

func (s *letterStore) Select(context.Context, changelog.Selector, int) ([]changelog.DeadLetter, error) {
	return s.letters, s.err
}

func (s *letterStore) Payload(context.Context, int64) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (s *letterStore) RecordFailure(context.Context, int64, string) error { return nil }

func (s *letterStore) Delete(_ context.Context, sel changelog.Selector) (int64, error) {
	if s.err != nil {
		return 0, s.err
	}
	n := int64(len(s.letters))
	s.letters = nil
	return n, nil
}

type answeringHook struct{}

func (answeringHook) Call(context.Context, string, string, modelhooks.HookConfigView, []byte, int) modelhooks.Outcome {
	return modelhooks.Outcome{Kind: modelhooks.OutcomeProceed}
}

func deadLetterHandler(cfg *config.Config, store *letterStore) http.Handler {
	svc := changelog.NewDeadLetters(store, answeringHook{}, func(f string) (string, error) { return f, nil }, nil)
	return fullHandler(cfg, func() *changelog.DeadLetters { return svc })
}

// fullHandler mounts the admin API the way the package's other tests do, with keyspace clients and
// a counter, because the cache routes dereference them whether or not a test is about the cache.
func fullHandler(cfg *config.Config, deadLetters func() *changelog.DeadLetters) http.Handler {
	ks := keyspacetest.New()
	return Handler(Deps{Config: cfg, Cache: ks, Platform: ks, Stats: restcache.NewCounter(), HookDeadLetters: deadLetters})
}

func sampleLetters(n int) []changelog.DeadLetter {
	out := make([]changelog.DeadLetter, n)
	for i := range out {
		out[i] = changelog.DeadLetter{ID: int64(i + 1), DeliveryID: "d", Function: "fn", Payload: json.RawMessage(`{}`)}
	}
	return out
}

func TestDeadLetterRoutesNeedTheServiceRoleKey(t *testing.T) {
	h := deadLetterHandler(&config.Config{ServiceRoleKey: "srk"}, &letterStore{})
	for _, path := range []string{"/hooks/dead-letters", "/hooks/dead-letters/replay", "/hooks/dead-letters/discard"} {
		if rec := call(t, h, http.MethodGet, path, "", ""); rec.Code != http.StatusForbidden {
			t.Errorf("%s without a key: want 403, got %d", path, rec.Code)
		}
		if rec := call(t, h, http.MethodGet, path, "wrong", ""); rec.Code != http.StatusForbidden {
			t.Errorf("%s with the wrong key: want 403, got %d", path, rec.Code)
		}
	}
}

func TestDeadLetterRoutesAnswer503WhereNoneAreKept(t *testing.T) {
	h := fullHandler(&config.Config{Mode: "dev", ServiceRoleKey: serviceKey}, nil)
	if rec := call(t, h, http.MethodGet, "/hooks/dead-letters", serviceKey, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", rec.Code)
	}
}

func TestListDeadLettersPagesAndHidesPayloads(t *testing.T) {
	store := &letterStore{letters: sampleLetters(2)}
	h := deadLetterHandler(&config.Config{ServiceRoleKey: "srk"}, store)
	rec := call(t, h, http.MethodGet, "/hooks/dead-letters?function=fn&after=7&limit=2", "srk", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body)
	}
	if store.lastList.Function != "fn" || store.lastList.After != 7 || store.lastList.Limit != 2 {
		t.Fatalf("filter not passed through: %+v", store.lastList)
	}
	var page struct {
		DeadLetters []map[string]any `json:"deadLetters"`
		Next        int64            `json:"next"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.DeadLetters) != 2 || page.Next != 2 {
		t.Fatalf("a full page names where the next begins: %+v", page)
	}
	if _, has := page.DeadLetters[0]["payload"]; has {
		t.Fatal("a listing must not carry payloads")
	}
}

func TestListDeadLettersRejectsABadCursor(t *testing.T) {
	h := deadLetterHandler(&config.Config{ServiceRoleKey: "srk"}, &letterStore{})
	if rec := call(t, h, http.MethodGet, "/hooks/dead-letters?after=x", "srk", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rec.Code)
	}
}

func TestListDeadLettersRejectsABadLimit(t *testing.T) {
	h := deadLetterHandler(&config.Config{ServiceRoleKey: "srk"}, &letterStore{})
	if rec := call(t, h, http.MethodGet, "/hooks/dead-letters?limit=x", "srk", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rec.Code)
	}
}

func TestDeadLetterActionsAnswer502WhenTheStoreFails(t *testing.T) {
	h := deadLetterHandler(&config.Config{ServiceRoleKey: "srk"}, &letterStore{letters: sampleLetters(1), err: errors.New("store down")})
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/hooks/dead-letters", ""},
		{http.MethodPost, "/hooks/dead-letters/replay", `{"function":"fn"}`},
		{http.MethodPost, "/hooks/dead-letters/discard", `{"function":"fn"}`},
	} {
		rec := call(t, h, c.method, c.path, "srk", c.body)
		if rec.Code != http.StatusBadGateway {
			t.Errorf("%s: want 502, got %d", c.path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "store down") {
			t.Errorf("%s: the store's reason should reach the caller: %s", c.path, rec.Body)
		}
	}
}

func TestReplayAndDiscardNeedASelection(t *testing.T) {
	store := &letterStore{letters: sampleLetters(1)}
	h := deadLetterHandler(&config.Config{ServiceRoleKey: "srk"}, store)
	for _, path := range []string{"/hooks/dead-letters/replay", "/hooks/dead-letters/discard"} {
		for _, body := range []string{`{}`, `not json`, `{"all":true}`} {
			if rec := call(t, h, http.MethodPost, path, "srk", body); rec.Code != http.StatusBadRequest {
				t.Errorf("%s %s: want 400, got %d", path, body, rec.Code)
			}
		}
	}
	if len(store.letters) != 1 {
		t.Fatal("a refused request must not remove anything")
	}
}

func TestReplayRunsTheSelectionAndReportsIt(t *testing.T) {
	store := &letterStore{letters: sampleLetters(1)}
	h := deadLetterHandler(&config.Config{ServiceRoleKey: "srk"}, store)
	rec := call(t, h, http.MethodPost, "/hooks/dead-letters/replay", "srk", `{"function":"fn"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"replayed"`) {
		t.Fatalf("got %d: %s", rec.Code, rec.Body)
	}
	if len(store.letters) != 0 {
		t.Fatal("an answered replay removes the dead letter")
	}
}

func TestDiscardReportsHowManyWentAndOnlyPostIsAllowed(t *testing.T) {
	store := &letterStore{letters: sampleLetters(3)}
	h := deadLetterHandler(&config.Config{ServiceRoleKey: "srk"}, store)
	if rec := call(t, h, http.MethodGet, "/hooks/dead-letters/discard", "srk", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("want 405, got %d", rec.Code)
	}
	rec := call(t, h, http.MethodPost, "/hooks/dead-letters/discard", "srk", `{"ids":[1,2,3]}`)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"discarded":3}` {
		t.Fatalf("got %d: %s", rec.Code, rec.Body)
	}
}
