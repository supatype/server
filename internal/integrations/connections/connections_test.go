package connections

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/supatype/server/internal/auth/crypto"
	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
)

const (
	rowID     = "11111111-2222-3333-4444-555555555555"
	plainKey  = "example_stored_key_value"
	otherPlan = "renewal_example_value"
)

func testKey(fill byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = fill
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func mustCipher(t *testing.T, keyID, key string, decrypt map[string]string) *Cipher {
	t.Helper()
	c, err := NewCipher(keyID, key, decrypt)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSealOpenRoundTripWrapped(t *testing.T) {
	keys := map[string]string{"k1": testKey(1)}
	c := mustCipher(t, "k1", keys["k1"], keys)
	sealed, err := c.Seal(rowID, PurposeKey, []byte(plainKey))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, plainKey) {
		t.Fatal("the sealed value contains the plain key")
	}
	if es := crypto.ParseEncryptedString(sealed); es == nil || es.KeyID != "k1" {
		t.Fatalf("the sealed value is not a wrapped string with key id k1: %q", sealed)
	}
	got, err := c.Open(rowID, PurposeKey, sealed)
	if err != nil || string(got) != plainKey {
		t.Fatalf("open = %q, %v", got, err)
	}
}

func TestSealRefusesWhenEncryptionIsOff(t *testing.T) {
	c := mustCipher(t, "", "", nil)
	sealed, err := c.Seal(rowID, PurposeKey, []byte(plainKey))
	if !errors.Is(err, ErrEncryptionKeyMissing) || sealed != "" {
		t.Fatalf("seal off = %q, %v", sealed, err)
	}
	if strings.Contains(err.Error(), plainKey) {
		t.Errorf("the error leaks the key: %v", err)
	}
}

func TestAPlainRowIsStillReadWhileEncryptionIsOff(t *testing.T) {
	c := mustCipher(t, "", "", nil)
	got, err := c.Open(rowID, PurposeKey, plainKey)
	if err != nil || string(got) != plainKey {
		t.Fatalf("open = %q, %v", got, err)
	}
}

func TestAPlainRowIsReadWhileEncryptionIsOn(t *testing.T) {
	keys := map[string]string{"k1": testKey(1)}
	c := mustCipher(t, "k1", keys["k1"], keys)
	got, err := c.Open(rowID, PurposeKey, plainKey)
	if err != nil || string(got) != plainKey {
		t.Fatalf("open plain = %q, %v", got, err)
	}
}

func TestAWrappedRowIsReadWithEncryptionLaterOffWhileTheKeyIsListed(t *testing.T) {
	keys := map[string]string{"k1": testKey(1)}
	on := mustCipher(t, "k1", keys["k1"], keys)
	sealed, err := on.Seal(rowID, PurposeKey, []byte(plainKey))
	if err != nil {
		t.Fatal(err)
	}
	off := mustCipher(t, "", "", keys)
	got, err := off.Open(rowID, PurposeKey, sealed)
	if err != nil || string(got) != plainKey {
		t.Fatalf("open with encryption off = %q, %v", got, err)
	}
}

func TestAMissingKeyIDIsAClearError(t *testing.T) {
	keys := map[string]string{"k1": testKey(1)}
	on := mustCipher(t, "k1", keys["k1"], keys)
	sealed, err := on.Seal(rowID, PurposeKey, []byte(plainKey))
	if err != nil {
		t.Fatal(err)
	}
	for name, list := range map[string]map[string]string{"empty list": nil, "other id only": {"k2": testKey(2)}} {
		t.Run(name, func(t *testing.T) {
			_, err := mustCipher(t, "", "", list).Open(rowID, PurposeKey, sealed)
			if !errors.Is(err, ErrEncryptionKeyMissing) {
				t.Fatalf("want ErrEncryptionKeyMissing, got %v", err)
			}
			if !strings.Contains(err.Error(), `"k1"`) {
				t.Errorf("the error does not name the key id: %v", err)
			}
			if strings.Contains(err.Error(), keys["k1"]) || strings.Contains(err.Error(), plainKey) {
				t.Errorf("the error leaks a key: %v", err)
			}
		})
	}
}

func TestAValueIsBoundToItsRowAndPurpose(t *testing.T) {
	keys := map[string]string{"k1": testKey(1)}
	c := mustCipher(t, "k1", keys["k1"], keys)
	sealed, err := c.Seal(rowID, PurposeKey, []byte(plainKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Open(rowID, PurposeRenewal, sealed); err == nil {
		t.Error("a key sealed for the key column opened as a renewal secret")
	}
	if _, err := c.Open("99999999-2222-3333-4444-555555555555", PurposeKey, sealed); err == nil {
		t.Error("a key sealed for one row opened on another")
	}
}

func TestRotationOldKeyStillOpens(t *testing.T) {
	old := map[string]string{"k1": testKey(1)}
	sealed, err := mustCipher(t, "k1", old["k1"], old).Seal(rowID, PurposeKey, []byte(plainKey))
	if err != nil {
		t.Fatal(err)
	}
	both := map[string]string{"k1": testKey(1), "k2": testKey(2)}
	next := mustCipher(t, "k2", both["k2"], both)
	got, err := next.Open(rowID, PurposeKey, sealed)
	if err != nil || string(got) != plainKey {
		t.Fatalf("open under rotation = %q, %v", got, err)
	}
}

func TestNewCipherRefusesAnUnusableKey(t *testing.T) {
	good := testKey(1)
	cases := map[string]struct {
		id, key string
		list    map[string]string
	}{
		"id without key":            {"k1", "", map[string]string{"k1": good}},
		"key without id":            {"", good, nil},
		"key not in list":           {"k1", good, map[string]string{"k2": good}},
		"key of the wrong length":   {"k1", "c2hvcnQ", map[string]string{"k1": "c2hvcnQ"}},
		"key that is not base64url": {"k1", "!!!", map[string]string{"k1": "!!!"}},
	}
	for name, tc := range cases {
		if _, err := NewCipher(tc.id, tc.key, tc.list); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// fakeStore is an in-memory connection table. It records every call so a test can prove a path never
// reached it.
type fakeStore struct {
	mu    sync.Mutex
	rows  map[string]*store.Connection
	calls int

	// Row locking and injected failures, used by the renewal tests (see renew_test.go).
	held map[string]bool
	cond *sync.Cond
	inj  injected
}

func newFakeStore() *fakeStore {
	f := &fakeStore{rows: map[string]*store.Connection{}, held: map[string]bool{}}
	f.cond = sync.NewCond(&f.mu)
	return f
}

func (f *fakeStore) GetConnection(_ context.Context, integration, tenant string) (*store.Connection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if err := f.failLocked("get"); err != nil {
		return nil, err
	}
	if r, ok := f.rows[integration+"|"+tenant]; ok {
		return r, nil
	}
	return nil, store.ErrNoConnection
}

func (f *fakeStore) HasConnection(_ context.Context, integration, tenant string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	r, ok := f.rows[integration+"|"+tenant]
	return ok && r.State != store.ConnectionRemoved, nil
}

func (f *fakeStore) PutConnection(_ context.Context, in store.PutConnection) (*store.Connection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if err := f.failLocked("put"); err != nil {
		return nil, err
	}
	sealed, err := in.Seal(rowID)
	if err != nil {
		return nil, err
	}
	r := &store.Connection{
		ID: rowID, Integration: in.Integration, Tenant: in.Tenant, State: store.ConnectionActive,
		KeyKind: in.KeyKind, Scopes: in.Scopes, KeySealed: sealed.Key, KeyExpiresAt: in.KeyExpiresAt,
		RenewalSealed: sealed.Renewal, RenewalExpiresAt: in.RenewalExpiresAt, KeyID: sealed.KeyID,
		EventSecretSealed: sealed.EventSecret,
	}
	if in.Pasted != nil {
		r.Details, r.SetupState, r.ConnectedBy = in.Pasted.Details, in.Pasted.SetupState, &in.Pasted.ConnectedBy
		if site := in.Pasted.SiteAddress; site != "" {
			r.SiteAddress = &site
		} else if was := f.rows[in.Integration+"|"+in.Tenant]; was != nil {
			r.SiteAddress = was.SiteAddress
		}
	}
	if was := f.rows[in.Integration+"|"+in.Tenant]; was != nil && was.KeySealed != nil {
		r.Replaced = was
	}
	f.rows[in.Integration+"|"+in.Tenant] = r
	return r, nil
}

type mapSecrets map[string]string

func (m mapSecrets) Lookup(name string) (string, bool) { v, ok := m[name]; return v, ok && v != "" }

func testSet() *spec.Set {
	return &spec.Set{Integrations: map[string]spec.Integration{
		"stored": {Name: "stored", Connection: &spec.Connection{Obtain: "token-exchange"}},
		"fixed": {Name: "fixed", Connection: &spec.Connection{
			Obtain: "static", Key: &spec.SecretRef{Env: []string{"FIXED_KEY"}},
		}},
		"bare": {Name: "bare"},
	}}
}

func newTestManager(t *testing.T, st *fakeStore, c *Cipher, secrets spec.Secrets) *Manager {
	t.Helper()
	return NewManager(st, c, testSet, secrets)
}

// onCipher is a cipher with encryption on, the only kind that can write.
func onCipher(t *testing.T) *Cipher {
	t.Helper()
	keys := map[string]string{"k1": testKey(1)}
	return mustCipher(t, "k1", keys["k1"], keys)
}

func TestCurrentReturnsAStoredKeyWrapped(t *testing.T) {
	st := newFakeStore()
	m := newTestManager(t, st, onCipher(t), mapSecrets{})
	ctx := context.Background()
	if _, err := m.Save(ctx, SaveRequest{
		Integration: "stored", Tenant: "t1", KeyKind: "token-exchange", Scopes: []string{"read"},
		Key: plainKey, Renewal: otherPlan,
	}); err != nil {
		t.Fatal(err)
	}
	row := st.rows["stored|t1"]
	if row.KeyID == nil || *row.KeyID != "k1" || strings.Contains(*row.KeySealed, plainKey) || strings.Contains(*row.RenewalSealed, otherPlan) {
		t.Fatalf("the row is not wrapped: %+v", row)
	}
	got, err := m.Current(ctx, "stored", "t1")
	if err != nil || got.Value != plainKey || got.Kind != "token-exchange" || len(got.Scopes) != 1 {
		t.Fatalf("current = %+v, %v", got, err)
	}
}

func TestCurrentReadsAnOlderPlainRowWithEncryptionOffOrOn(t *testing.T) {
	for name, c := range map[string]*Cipher{"off": mustCipher(t, "", "", nil), "on": onCipher(t)} {
		t.Run(name, func(t *testing.T) {
			st := newFakeStore()
			plain := plainKey
			st.rows["stored|t1"] = &store.Connection{
				ID: rowID, Integration: "stored", Tenant: "t1", State: store.ConnectionActive,
				KeyKind: "token-exchange", KeySealed: &plain,
			}
			got, err := newTestManager(t, st, c, mapSecrets{}).Current(context.Background(), "stored", "t1")
			if err != nil || got.Value != plainKey {
				t.Fatalf("current = %+v, %v", got, err)
			}
		})
	}
}

func TestSaveWithEncryptionOffIsRefusedAndStoresNothing(t *testing.T) {
	st := newFakeStore()
	m := newTestManager(t, st, mustCipher(t, "", "", nil), mapSecrets{})
	_, err := m.Save(context.Background(), SaveRequest{
		Integration: "stored", Tenant: "t1", KeyKind: "token-exchange", Key: plainKey, Renewal: otherPlan,
	})
	if !errors.Is(err, ErrEncryptionKeyMissing) {
		t.Fatalf("want ErrEncryptionKeyMissing, got %v", err)
	}
	if len(st.rows) != 0 {
		t.Errorf("a row was stored: %+v", st.rows)
	}
	if ok, _ := m.Has(context.Background(), "stored", "t1"); ok {
		t.Error("the tenant became known")
	}
}

func TestCurrentErrorsForAMissingOrUnusableConnection(t *testing.T) {
	st := newFakeStore()
	m := newTestManager(t, st, onCipher(t), mapSecrets{})
	ctx := context.Background()
	if _, err := m.Current(ctx, "stored", "nobody"); !errors.Is(err, ErrNoConnection) {
		t.Errorf("no row: got %v", err)
	}
	if _, err := m.Current(ctx, "unknown", "t1"); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("unknown integration: got %v", err)
	}
	if _, err := m.Current(ctx, "bare", "t1"); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("no connection block: got %v", err)
	}
	if _, err := m.Save(ctx, SaveRequest{Integration: "stored", Tenant: "t1", KeyKind: "token-exchange", Key: plainKey}); err != nil {
		t.Fatal(err)
	}
	st.rows["stored|t1"].State = store.ConnectionNeedsReauth
	if _, err := m.Current(ctx, "stored", "t1"); !errors.Is(err, ErrNeedsReauth) {
		t.Errorf("needs_reauth: got %v", err)
	}
	st.rows["stored|t1"].State = store.ConnectionRemoved
	if _, err := m.Current(ctx, "stored", "t1"); !errors.Is(err, ErrRemoved) {
		t.Errorf("removed: got %v", err)
	}
}

func TestCurrentNamesTheMissingKeyIDWhenAStoredRowCannotBeOpened(t *testing.T) {
	keys := map[string]string{"k1": testKey(1)}
	st := newFakeStore()
	wrapped := newTestManager(t, st, mustCipher(t, "k1", keys["k1"], keys), mapSecrets{})
	ctx := context.Background()
	if _, err := wrapped.Save(ctx, SaveRequest{Integration: "stored", Tenant: "t1", KeyKind: "token-exchange", Key: plainKey}); err != nil {
		t.Fatal(err)
	}
	lost := newTestManager(t, st, mustCipher(t, "", "", nil), mapSecrets{})
	_, err := lost.Current(ctx, "stored", "t1")
	if !errors.Is(err, ErrEncryptionKeyMissing) || !strings.Contains(err.Error(), `"k1"`) {
		t.Fatalf("want a missing key id error naming k1, got %v", err)
	}
	if strings.Contains(err.Error(), plainKey) {
		t.Errorf("the error leaks the key: %v", err)
	}
}

func TestHas(t *testing.T) {
	st := newFakeStore()
	m := newTestManager(t, st, onCipher(t), mapSecrets{})
	ctx := context.Background()
	if ok, err := m.Has(ctx, "stored", "t1"); err != nil || ok {
		t.Fatalf("before save: %v, %v", ok, err)
	}
	if _, err := m.Save(ctx, SaveRequest{Integration: "stored", Tenant: "t1", KeyKind: "token-exchange", Key: plainKey}); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.Has(ctx, "stored", "t1"); err != nil || !ok {
		t.Fatalf("after save: %v, %v", ok, err)
	}
	if ok, _ := m.Has(ctx, "stored", "t2"); ok {
		t.Error("another tenant must not be known")
	}
	if ok, _ := m.Has(ctx, "other", "t1"); ok {
		t.Error("another integration must not be known")
	}
	st.rows["stored|t1"].State = store.ConnectionRemoved
	if ok, _ := m.Has(ctx, "stored", "t1"); ok {
		t.Error("a removed connection is not a known tenant")
	}
}

func TestStaticKeysNeverTouchTheStore(t *testing.T) {
	st := newFakeStore()
	m := newTestManager(t, st, mustCipher(t, "", "", nil), mapSecrets{"FIXED_KEY": "static_value"})
	for _, tenant := range []string{"", "t1", "t2"} {
		got, err := m.Current(context.Background(), "fixed", tenant)
		if err != nil || got.Value != "static_value" || got.Kind != "static" {
			t.Fatalf("tenant %q: %+v, %v", tenant, got, err)
		}
	}
	if st.calls != 0 {
		t.Errorf("a static key reached the store %d times", st.calls)
	}
}

func TestAStaticKeyWithNoValueIsSecretMissing(t *testing.T) {
	st := newFakeStore()
	m := newTestManager(t, st, mustCipher(t, "", "", nil), mapSecrets{})
	_, err := m.Current(context.Background(), "fixed", "t1")
	if !errors.Is(err, spec.ErrSecretMissing) {
		t.Fatalf("want ErrSecretMissing, got %v", err)
	}
	if st.calls != 0 {
		t.Error("the store was reached")
	}
}
