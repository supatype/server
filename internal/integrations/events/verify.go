package events

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/supatype/server/internal/integrations/spec"
)

// DefaultTolerance is how far a signed timestamp may sit from now, in either direction, when the
// definition sets no tolerance.
const DefaultTolerance = 5 * time.Minute

// ErrStyleUnavailable is returned for a signature style this server does not build.
var ErrStyleUnavailable = errors.New("signature style is not available in this server")

// ErrInvalidSignature is returned when the header is missing or no secret produces it.
var ErrInvalidSignature = errors.New("invalid signature")

// ErrTimestampOutOfRange is returned when a signed timestamp is too old or too far ahead. It wraps
// ErrInvalidSignature.
var ErrTimestampOutOfRange = fmt.Errorf("%w: timestamp is outside the tolerance", ErrInvalidSignature)

// Verify checks the signature of a delivery over the exact raw body. Each secret is tried, so a
// rotation accepts both the current and the previous one. now is the clock for the timestamp style.
func Verify(sig spec.Signature, secrets []string, header http.Header, body []byte, now time.Time) error {
	check, ok := verifiers[sig.Style]
	if !ok {
		return fmt.Errorf("%w: %s", ErrStyleUnavailable, sig.Style)
	}
	return check(sig, secrets, header, body, now)
}

// verifiers maps each signature style to the code that checks it. spec.SignatureStyles is the list
// of styles a definition may name; a test holds the two to the same set.
var verifiers = map[string]func(sig spec.Signature, secrets []string, header http.Header, body []byte, now time.Time) error{
	"hmac-base64": func(sig spec.Signature, secrets []string, header http.Header, body []byte, _ time.Time) error {
		return verifyBase64(sig, secrets, header, body)
	},
	"hmac-hex": func(sig spec.Signature, secrets []string, header http.Header, body []byte, _ time.Time) error {
		return verifyHex(sig, secrets, header, body)
	},
	"timestamp-hmac-hex": verifyTimestamp,
}

// verifyBase64 expects the header to hold the base64 of HMAC-SHA256(secret, body).
func verifyBase64(sig spec.Signature, secrets []string, header http.Header, body []byte) error {
	got, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header.Get(sig.Header)))
	if err != nil || !anySecretMatches(got, secrets, body) {
		return ErrInvalidSignature
	}
	return nil
}

// verifyHex expects the header to hold the hex of HMAC-SHA256(secret, body), after the definition's
// prefix when it names one.
func verifyHex(sig spec.Signature, secrets []string, header http.Header, body []byte) error {
	value := strings.TrimSpace(header.Get(sig.Header))
	if sig.Prefix != "" {
		rest, found := strings.CutPrefix(value, sig.Prefix)
		if !found {
			return ErrInvalidSignature
		}
		value = rest
	}
	got, err := hex.DecodeString(value)
	if err != nil || !anySecretMatches(got, secrets, body) {
		return ErrInvalidSignature
	}
	return nil
}

// verifyTimestamp expects the header "t=<unix seconds>,v1=<hex>" (v1 may repeat) and signs the
// string "<t>.<body>". The timestamp must be within the tolerance of now, either direction.
func verifyTimestamp(sig spec.Signature, secrets []string, header http.Header, body []byte, now time.Time) error {
	stamp, candidates := parseTimestampHeader(header.Get(sig.Header))
	secs, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || len(candidates) == 0 {
		return ErrInvalidSignature
	}
	tolerance := DefaultTolerance
	if sig.ToleranceSeconds > 0 {
		tolerance = time.Duration(sig.ToleranceSeconds) * time.Second
	}
	if now.Sub(time.Unix(secs, 0)).Abs() > tolerance {
		return ErrTimestampOutOfRange
	}
	signed := append([]byte(stamp+"."), body...)
	for _, c := range candidates {
		got, err := hex.DecodeString(c)
		if err == nil && anySecretMatches(got, secrets, signed) {
			return nil
		}
	}
	return ErrInvalidSignature
}

// parseTimestampHeader splits "t=...,v1=...,v1=..." into the timestamp and every v1 value.
func parseTimestampHeader(value string) (string, []string) {
	var stamp string
	var candidates []string
	for _, part := range strings.Split(value, ",") {
		key, val, found := strings.Cut(strings.TrimSpace(part), "=")
		switch {
		case !found:
		case key == "t":
			stamp = val
		case key == "v1":
			candidates = append(candidates, val)
		}
	}
	return stamp, candidates
}

// anySecretMatches reports whether got is HMAC-SHA256 of payload under any secret. Every secret is
// tried and every compare is constant time, so timing does not say which secret matched.
func anySecretMatches(got []byte, secrets []string, payload []byte) bool {
	if len(got) == 0 {
		return false
	}
	matched := false
	for _, secret := range secrets {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(payload)
		if hmac.Equal(got, mac.Sum(nil)) {
			matched = true
		}
	}
	return matched
}
