package events

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/supatype/server/internal/integrations/spec"
)

// maxEventIDChars matches the check on integrations.events.event_id.
const maxEventIDChars = 200

// locate reads the value a locator names, from a header or from a path in the decoded body. An
// absent or non-scalar value reads as empty.
func locate(loc spec.Locator, header http.Header, body any) string {
	if loc.Header != "" {
		return strings.TrimSpace(header.Get(loc.Header))
	}
	val, ok := spec.Get(body, loc.Body)
	if !ok {
		return ""
	}
	switch v := val.(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return v.String()
	}
	return ""
}

// decodeBody parses the raw body as JSON. Numbers stay exact so a numeric id is not rounded.
func decodeBody(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data after the JSON value")
	}
	return out, nil
}

// checkID refuses an id the table could not hold.
func checkID(id string) bool {
	return id != "" && utf8.RuneCountInString(id) <= maxEventIDChars
}

// tenantMatcher anchors the integration's pattern, or returns nil when it sets none.
func tenantMatcher(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, nil
	}
	return regexp.Compile(`^(?:` + pattern + `)$`)
}

// storedHeaders is what is kept of the request headers: the id, topic and tenant headers the
// definition names and its keepHeaders, under lower case names. The signature header is not kept.
func storedHeaders(ev *spec.Events, header http.Header) map[string]string {
	names := append([]string{}, ev.KeepHeaders...)
	for _, loc := range []*spec.Locator{&ev.ID, &ev.Topic, ev.Tenant} {
		if loc != nil && loc.Header != "" {
			names = append(names, loc.Header)
		}
	}
	out := map[string]string{}
	for _, name := range names {
		if strings.EqualFold(name, ev.Signature.Header) {
			continue
		}
		if v := header.Get(name); v != "" {
			out[strings.ToLower(name)] = v
		}
	}
	return out
}
