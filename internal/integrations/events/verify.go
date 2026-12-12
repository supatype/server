package events

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/supatype/server/internal/integrations/spec"
)

// ErrStyleUnavailable is returned for a signature style the definition may name but this server does
// not build yet.
var ErrStyleUnavailable = errors.New("signature style is not available in this server")

// ErrInvalidSignature is returned when the header is missing or no secret produces it.
var ErrInvalidSignature = errors.New("invalid signature")

// Verify checks the signature of a delivery over the exact raw body. Each secret is tried in
// order, so a rotation accepts both the current and the previous one.
func Verify(sig spec.Signature, secrets []string, header http.Header, body []byte) error {
	switch sig.Style {
	case "hmac-base64":
		return verifyBase64(sig, secrets, header, body)
	default:
		return fmt.Errorf("%w: %s", ErrStyleUnavailable, sig.Style)
	}
}

// verifyBase64 expects the header to hold the base64 of HMAC-SHA256(secret, body). The compare is
// on the decoded bytes and constant time.
func verifyBase64(sig spec.Signature, secrets []string, header http.Header, body []byte) error {
	got, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header.Get(sig.Header)))
	if err != nil || len(got) == 0 {
		return ErrInvalidSignature
	}
	matched := false
	for _, secret := range secrets {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		if hmac.Equal(got, mac.Sum(nil)) {
			matched = true
		}
	}
	if !matched {
		return ErrInvalidSignature
	}
	return nil
}
