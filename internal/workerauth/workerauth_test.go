package workerauth

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func request(t *testing.T, method, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// One signed call, held by the tests of every side that signs or checks one: this, the functions
// worker's call-signature.test.ts and the control plane's worker-secret.test.ts. Change it in all three.
const (
	exampleSecret  = "shared-example-worker-secret"
	exampleSeconds = 1767225600
	exampleNonce   = "000102030405060708090a0b0c0d0e0f"
	exampleURL     = "http://worker:8001/functions/v1/hooks/on%20post?a=1&b=two%20words"
	exampleHeader  = "v1.1767225600.000102030405060708090a0b0c0d0e0f.259fcb5d5ca68697074923110272378e68e98e48db2fa61b6ecdeb2f3b66df28"
)

func TestSignatureOfTheExampleEverySideHolds(t *testing.T) {
	if got := signature(exampleSecret, exampleSeconds, exampleNonce, request(t, http.MethodPost, exampleURL)); got != exampleHeader {
		t.Errorf("signature = %s, want %s", got, exampleHeader)
	}
}

// Whatever of the call differs, the signature does: none of it can be swapped under a signature.
func TestSignatureCoversTheWholeCall(t *testing.T) {
	for name, got := range map[string]string{
		"secret": signature("another", exampleSeconds, exampleNonce, request(t, http.MethodPost, exampleURL)),
		"time":   signature(exampleSecret, exampleSeconds+1, exampleNonce, request(t, http.MethodPost, exampleURL)),
		"nonce":  signature(exampleSecret, exampleSeconds, strings.Repeat("0", 32), request(t, http.MethodPost, exampleURL)),
		"method": signature(exampleSecret, exampleSeconds, exampleNonce, request(t, http.MethodPut, exampleURL)),
		"path":   signature(exampleSecret, exampleSeconds, exampleNonce, request(t, http.MethodPost, strings.Replace(exampleURL, "on%20post", "other", 1))),
		"query":  signature(exampleSecret, exampleSeconds, exampleNonce, request(t, http.MethodPost, strings.Replace(exampleURL, "a=1", "a=2", 1))),
	} {
		if got[strings.LastIndex(got, "."):] == exampleHeader[strings.LastIndex(exampleHeader, "."):] {
			t.Errorf("another %s has the same signature", name)
		}
	}
}

func TestSignIsTimedAndNeverTheSameTwice(t *testing.T) {
	form := regexp.MustCompile(`^v1\.(\d{10})\.[0-9a-f]{32}\.[0-9a-f]{64}$`)
	req := request(t, http.MethodGet, exampleURL)
	seen := map[string]bool{}
	for range 3 {
		// The same request sent again, as a retry would.
		Sign(req, exampleSecret)
		value := strings.Join(req.Header.Values(Header), ", ")
		match := form.FindStringSubmatch(value)
		if match == nil || seen[value] {
			t.Fatalf("header = %q, repeated: %v", value, seen[value])
		}
		seen[value] = true
		if at, _ := strconv.ParseInt(match[1], 10, 64); time.Now().Unix()-at > 5 {
			t.Errorf("signed at %d", at)
		}
	}
}

// The worker trims the secret it is given, so a stray space in the server's must not break every call.
func TestSignTrimsTheSecret(t *testing.T) {
	req := request(t, http.MethodPost, exampleURL)
	Sign(req, " "+exampleSecret+"\n")
	parts := strings.Split(req.Header.Get(Header), ".")
	at, _ := strconv.ParseInt(parts[1], 10, 64)
	if want := signature(exampleSecret, at, parts[2], req); req.Header.Get(Header) != want {
		t.Errorf("header = %q, want %q", req.Header.Get(Header), want)
	}
}

func TestSignAddsNothingWithoutASecret(t *testing.T) {
	for _, secret := range []string{"", "  "} {
		req := request(t, http.MethodGet, exampleURL)
		Sign(req, secret)
		if got := req.Header.Values(Header); len(got) != 0 {
			t.Errorf("secret %q: header = %v", secret, got)
		}
	}
}

func TestStripRemovesTheHeader(t *testing.T) {
	req := request(t, http.MethodGet, exampleURL)
	Sign(req, exampleSecret)
	Strip(req)
	if got := req.Header.Values(Header); len(got) != 0 {
		t.Errorf("header = %v", got)
	}
}
