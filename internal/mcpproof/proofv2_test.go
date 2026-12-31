package mcpproof

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The same vectors are checked, byte for byte, by the control plane's tests (mcp-proof.test.ts in
// supatype-cloud). Change them on both sides together.
const (
	vecKey   = "vector-key"
	vecNonce = "00112233445566778899aabbccddeeff"
)

var vecNow = time.Unix(1_800_000_000, 0)

func vecWithBody() Call {
	return Call{Method: "POST", Target: "/studio/proxy/rest/v1/posts?id=eq.1", Tenant: "abc", Token: "tok", Body: []byte(`{"title":"x"}`)}
}

func vecEmptyBody() Call {
	return Call{Method: "GET", Target: "/internal/mcp/account/orgs", Tenant: "platform", Token: "tok"}
}

func TestSharedVectorsMatchByteForByte(t *testing.T) {
	require.Equal(t, "v=2,t=1800000000,n="+vecNonce+",s=b011e4b04b025a94d90f6a1c094744f8e9134652219ecaa6c29a977b167ef2a8",
		SignWithNonce(vecKey, vecWithBody(), vecNow, vecNonce))
	require.Equal(t, "v=2,t=1800000000,n="+vecNonce+",s=22a55a011813cf795af95d37d79dba8f13152c4a48aa5c8333f1776fd9fab518",
		SignWithNonce(vecKey, vecEmptyBody(), vecNow, vecNonce))
	v1 := Call{Method: "GET", Target: "/studio/models", Tenant: "abc", Token: "tok"}
	require.Equal(t, "bcff4eca330eeae603f2308157511cb44d2f87f2c65dc43ca58d929ed55913e1", v1.mac(vecKey, proof{unix: 1_800_000_000}))
}

func TestAChangedBodyIsRefused(t *testing.T) {
	h := Sign("key", vecWithBody(), vecNow)
	require.True(t, Verify("key", h, vecWithBody(), vecNow))
	c := vecWithBody()
	c.Body = []byte(`{"title":"y"}`)
	require.False(t, Verify("key", h, c, vecNow), "another body")
	c.Body = nil
	require.False(t, Verify("key", h, c, vecNow), "the body dropped")
	empty := Sign("key", vecEmptyBody(), vecNow)
	e := vecEmptyBody()
	e.Body = []byte("x")
	require.False(t, Verify("key", empty, e, vecNow), "a body added to a bodiless proof")
}

func legacyV1(key string, c Call, now time.Time) string {
	p := proof{unix: now.Unix()}
	return "t=" + strconv.FormatInt(p.unix, 10) + ",s=" + c.mac(key, p)
}

func TestALegacyProofIsAcceptedOnlyWithAnEmptyBody(t *testing.T) {
	c := Call{Method: "GET", Target: "/studio/models", Tenant: "abc", Token: "tok"}
	h := legacyV1("key", c, vecNow)
	require.True(t, Verify("key", h, c, vecNow), "v1 without a body")
	c.Body = []byte("{}")
	require.False(t, Verify("key", h, c, vecNow), "v1 with a body")
}

func TestASecondUseOfTheSameProofIsRefused(t *testing.T) {
	cache := NewReplayCache(0)
	c := vecWithBody()
	h := Sign("key", c, vecNow)
	require.True(t, VerifyOnce(cache, "key", h, c, vecNow))
	require.False(t, VerifyOnce(cache, "key", h, c, vecNow), "replayed")
	require.False(t, VerifyOnce(cache, "key", h, c, vecNow.Add(30*time.Second)), "replayed later in the window")
	require.True(t, VerifyOnce(cache, "key", Sign("key", c, vecNow), c, vecNow), "the same call signed again has a new nonce")
}

func TestTheCacheIsBoundedAndEvictsExpiredEntries(t *testing.T) {
	cache := NewReplayCache(2)
	exp := vecNow.Add(MaxSkew)
	require.True(t, cache.Admit("a", exp, vecNow))
	require.True(t, cache.Admit("b", exp, vecNow))
	require.False(t, cache.Admit("c", exp, vecNow), "full of live entries, fail closed")
	require.True(t, cache.Admit("c", exp.Add(MaxSkew), exp), "expired entries make room")
	require.Len(t, cache.seen, 1)
}

func TestVerifyRequestHashesTheBodyAndForwardsItIntact(t *testing.T) {
	body := `{"title":"x"}`
	build := func(sign string) *http.Request {
		r := httptest.NewRequest("POST", "/studio/proxy/rest/v1/posts?id=eq.1", strings.NewReader(body))
		r.Header.Set(Header, sign)
		return r
	}
	c := vecWithBody()
	c.Tenant = ""
	r := build(Sign("key", c, time.Now()))
	require.True(t, VerifyRequest(NewReplayCache(0), "key", r, "", "tok", time.Now()))
	got, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	require.Equal(t, body, string(got), "the body is still there to forward")

	tampered := build(Sign("key", c, time.Now()))
	tampered.Body = io.NopCloser(strings.NewReader(`{"title":"evil"}`))
	require.False(t, VerifyRequest(NewReplayCache(0), "key", tampered, "", "tok", time.Now()))
	again, _ := io.ReadAll(tampered.Body)
	require.Equal(t, `{"title":"evil"}`, string(again), "a refused body is also put back")
}

func TestABodyOverTheCapIsRefused(t *testing.T) {
	r := httptest.NewRequest("POST", "/x", strings.NewReader(strings.Repeat("a", MaxBodyBytes+1)))
	r.Header.Set(Header, Sign("key", Call{Method: "POST", Target: "/x", Token: "t"}, time.Now()))
	require.False(t, VerifyRequest(nil, "key", r, "", "t", time.Now()))
}

// A body already in memory is judged where it is and can be read again afterwards.
func TestAHeldBodyIsVerifiedWithoutACopy(t *testing.T) {
	sent := []byte(`{"a":1}`)
	r := httptest.NewRequest(http.MethodPost, "/x", nil)
	held := NewBody(sent)
	r.Body = held
	got, ok := takeBody(r)
	if !ok || &got[0] != &sent[0] || r.Body != held {
		t.Fatalf("the held body was copied or replaced: %q, %v", got, ok)
	}
	if first, _ := io.ReadAll(r.Body); string(first) != string(sent) || string(held.Bytes()) != string(sent) || held.Close() != nil {
		t.Errorf("read %q, held %q", first, held.Bytes())
	}
}
