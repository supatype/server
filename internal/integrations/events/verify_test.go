package events

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
)

var verifyNow = time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

func hexMAC(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func headerWith(value string) http.Header {
	h := http.Header{}
	if value != "" {
		h.Set(sigHeader, value)
	}
	return h
}

func TestHexStyleVerifiesTheRawBody(t *testing.T) {
	sig := spec.Signature{Style: "hmac-hex", Header: sigHeader}
	secrets := []string{testSecret}
	body := []byte(goodBody)
	cases := map[string]struct {
		header string
		ok     bool
	}{
		"good":        {hexMAC(testSecret, goodBody), true},
		"other body":  {hexMAC(testSecret, goodBody+" "), false},
		"other key":   {hexMAC("another", goodBody), false},
		"missing":     {"", false},
		"not hex":     {"zz", false},
		"upper case":  {strings.ToUpper(hexMAC(testSecret, goodBody)), true},
		"base64 form": {"AAAA", false},
	}
	for name, c := range cases {
		err := Verify(sig, secrets, headerWith(c.header), body, verifyNow)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", name, err, c.ok)
		}
	}
}

func TestHexStyleRequiresTheConfiguredPrefix(t *testing.T) {
	sig := spec.Signature{Style: "hmac-hex", Header: sigHeader, Prefix: "sha256="}
	body := []byte(goodBody)
	good := "sha256=" + hexMAC(testSecret, goodBody)
	if err := Verify(sig, []string{testSecret}, headerWith(good), body, verifyNow); err != nil {
		t.Errorf("good prefixed signature refused: %v", err)
	}
	if err := Verify(sig, []string{testSecret}, headerWith(hexMAC(testSecret, goodBody)), body, verifyNow); err == nil {
		t.Error("a signature without the prefix was accepted")
	}
}

func TestHexStyleTriesThePreviousSecret(t *testing.T) {
	sig := spec.Signature{Style: "hmac-hex", Header: sigHeader}
	err := Verify(sig, []string{"fresh", testSecret}, headerWith(hexMAC(testSecret, goodBody)), []byte(goodBody), verifyNow)
	if err != nil {
		t.Errorf("previous secret refused: %v", err)
	}
}

func stampHeader(secret string, at time.Time, body string) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	return "t=" + ts + ",v1=" + hexMAC(secret, ts+"."+body)
}

func TestTimestampStyleAcceptsAFreshSignature(t *testing.T) {
	sig := spec.Signature{Style: "timestamp-hmac-hex", Header: sigHeader}
	header := headerWith(stampHeader(testSecret, verifyNow.Add(-time.Minute), goodBody))
	if err := Verify(sig, []string{testSecret}, header, []byte(goodBody), verifyNow); err != nil {
		t.Errorf("good signature refused: %v", err)
	}
}

func TestTimestampStyleRefusesStaleAndFutureTimestamps(t *testing.T) {
	sig := spec.Signature{Style: "timestamp-hmac-hex", Header: sigHeader}
	for name, at := range map[string]time.Time{
		"stale":      verifyNow.Add(-5*time.Minute - time.Second),
		"future":     verifyNow.Add(5*time.Minute + time.Second),
		"far future": verifyNow.Add(24 * time.Hour),
		"long ago":   verifyNow.Add(-24 * time.Hour),
	} {
		header := headerWith(stampHeader(testSecret, at, goodBody))
		err := Verify(sig, []string{testSecret}, header, []byte(goodBody), verifyNow)
		if !errors.Is(err, ErrTimestampOutOfRange) || !errors.Is(err, ErrInvalidSignature) {
			t.Errorf("%s: err = %v, want ErrTimestampOutOfRange", name, err)
		}
	}
}

func TestTimestampStyleAcceptsTheEdgesOfTheWindow(t *testing.T) {
	sig := spec.Signature{Style: "timestamp-hmac-hex", Header: sigHeader}
	for _, at := range []time.Time{verifyNow.Add(-5 * time.Minute), verifyNow.Add(5 * time.Minute)} {
		header := headerWith(stampHeader(testSecret, at, goodBody))
		if err := Verify(sig, []string{testSecret}, header, []byte(goodBody), verifyNow); err != nil {
			t.Errorf("edge %v refused: %v", at, err)
		}
	}
}

func TestTimestampStyleHonoursTheDefinitionsTolerance(t *testing.T) {
	sig := spec.Signature{Style: "timestamp-hmac-hex", Header: sigHeader, ToleranceSeconds: 30}
	header := headerWith(stampHeader(testSecret, verifyNow.Add(-time.Minute), goodBody))
	if err := Verify(sig, []string{testSecret}, header, []byte(goodBody), verifyNow); !errors.Is(err, ErrTimestampOutOfRange) {
		t.Errorf("err = %v, want out of range under a 30 second tolerance", err)
	}
}

func TestTimestampStyleRefusesABadSignature(t *testing.T) {
	sig := spec.Signature{Style: "timestamp-hmac-hex", Header: sigHeader}
	ts := strconv.FormatInt(verifyNow.Unix(), 10)
	cases := map[string]string{
		"wrong key":      stampHeader("another", verifyNow, goodBody),
		"other body":     stampHeader(testSecret, verifyNow, goodBody+" "),
		"missing":        "",
		"no timestamp":   "v1=" + hexMAC(testSecret, ts+"."+goodBody),
		"no signature":   "t=" + ts,
		"bad timestamp":  "t=abc,v1=" + hexMAC(testSecret, "abc."+goodBody),
		"body only":      "t=" + ts + ",v1=" + hexMAC(testSecret, goodBody),
		"timestamp swap": "t=" + strconv.FormatInt(verifyNow.Unix()+1, 10) + ",v1=" + hexMAC(testSecret, ts+"."+goodBody),
		"not hex":        "t=" + ts + ",v1=zz",
	}
	for name, value := range cases {
		err := Verify(sig, []string{testSecret}, headerWith(value), []byte(goodBody), verifyNow)
		if !errors.Is(err, ErrInvalidSignature) {
			t.Errorf("%s: err = %v, want ErrInvalidSignature", name, err)
		}
	}
}

func TestTimestampStyleTriesEverySecretAndEveryV1(t *testing.T) {
	sig := spec.Signature{Style: "timestamp-hmac-hex", Header: sigHeader}
	ts := strconv.FormatInt(verifyNow.Unix(), 10)
	value := "t=" + ts + ",v1=" + hexMAC("unrelated", ts+"."+goodBody) + ",v1=" + hexMAC(testSecret, ts+"."+goodBody)
	if err := Verify(sig, []string{"fresh", testSecret}, headerWith(value), []byte(goodBody), verifyNow); err != nil {
		t.Errorf("rotation with two v1 values refused: %v", err)
	}
}

func TestAnUnknownStyleIsUnavailable(t *testing.T) {
	err := Verify(spec.Signature{Style: "rot13", Header: sigHeader}, []string{testSecret}, headerWith("x"), nil, verifyNow)
	if !errors.Is(err, ErrStyleUnavailable) {
		t.Errorf("err = %v", err)
	}
}

func TestTheHandlerAcceptsHexAndTimestampStyles(t *testing.T) {
	for _, style := range []string{"hmac-hex", "timestamp-hmac-hex"} {
		g := newRig(t)
		g.it.Events.Signature.Style = style
		header := hexMAC(testSecret, goodBody)
		if style == "timestamp-hmac-hex" {
			header = stampHeader(testSecret, time.Now(), goodBody)
		}
		code, out := g.serve("acme", goodBody, func(r *http.Request) { r.Header.Set(sigHeader, header) })
		if code != 200 || out["received"] != true {
			t.Errorf("%s: %d %v", style, code, out)
		}
	}
}

func TestTheHandlerRefusesAStaleTimestampWith401(t *testing.T) {
	g := newRig(t)
	g.it.Events.Signature.Style = "timestamp-hmac-hex"
	stale := stampHeader(testSecret, time.Now().Add(-time.Hour), goodBody)
	code, out := g.serve("acme", goodBody, func(r *http.Request) { r.Header.Set(sigHeader, stale) })
	if code != 401 || out["code"] != "invalid_signature" || len(g.store.rows) != 0 {
		t.Errorf("answer = %d %v", code, out)
	}
}

func TestTheHandlerClockDecidesTheWindow(t *testing.T) {
	g := newRig(t)
	g.it.Events.Signature.Style = "timestamp-hmac-hex"
	set := &spec.Set{Integrations: map[string]spec.Integration{"acme": g.it}}
	h := Handler(func() *spec.Set { return set }, func() Inserter { return g.store },
		fakeSecrets{"ACME_SECRET": testSecret}, fakeConnected{has: true}).(*handler)
	h.now = func() time.Time { return verifyNow }
	mux := http.NewServeMux()
	mux.Handle("POST /events/v1/{integration}", h)
	req := httptest.NewRequest(http.MethodPost, "/events/v1/acme", strings.NewReader(goodBody))
	req.Header.Set(sigHeader, stampHeader(testSecret, verifyNow, goodBody))
	req.Header.Set("X-Event-Id", "e")
	req.Header.Set("X-Event-Topic", "t")
	req.Header.Set("X-Event-Tenant", "account-one.example.test")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("answer = %d %s", rec.Code, rec.Body.String())
	}
}
