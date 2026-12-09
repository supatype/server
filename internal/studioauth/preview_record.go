package studioauth

import (
	"encoding/json"
	"errors"
	"strings"
)

// A preview link to a record names it by id, or, for a model keyed on several fields, by a key object
// holding every key field. The link table has one text column for the record, so a key object is kept
// there as canonical text: Go's json.Marshal of a map of strings, which sorts the keys and writes every
// value as a string, so {"seat":3,"org":"acme"} and {"org":"acme","seat":"3"} are one record. Only this
// server writes and compares that text. The token the link buys carries the object itself, as
// preview.record_key.

var (
	errBothRecordForms = errors.New("send recordId or recordKey, not both")
	errRecordKeyShape  = errors.New("recordKey must be an object of strings or numbers")
	// errNoRecordForm means neither was sent. The caller words it, since a mint and a listing say it
	// differently.
	errNoRecordForm = errors.New("no record named")
)

// recordRef is the record a link covers, by ID or by Key.
type recordRef struct {
	ID  string
	Key map[string]string
}

// parseRecordRef reads the record a request names from its recordId and recordKey. A blank recordId
// counts as absent. Exactly one must be given.
func parseRecordRef(id string, key json.RawMessage) (recordRef, error) {
	id = strings.TrimSpace(id)
	switch {
	case id != "" && len(key) > 0:
		return recordRef{}, errBothRecordForms
	case len(key) > 0:
		parts, err := parseKeyObject(key)
		return recordRef{Key: parts}, err
	case id != "":
		return recordRef{ID: id}, nil
	}
	return recordRef{}, errNoRecordForm
}

// parseKeyObject reads a non-empty JSON object whose values are strings or numbers, each as text.
func parseKeyObject(raw json.RawMessage) (map[string]string, error) {
	var parts map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return nil, errRecordKeyShape
	}
	key := make(map[string]string, len(parts))
	for column, value := range parts {
		text, ok := keyPartText(value)
		if !ok {
			return nil, errRecordKeyShape
		}
		key[column] = text
	}
	return key, nil
}

// keyPartText is a JSON string, or a JSON number as written, as text. Booleans, null, lists and objects
// are not key values.
func keyPartText(raw json.RawMessage) (string, bool) {
	// Decided by the first byte: json.Unmarshal reads null into a string as "", and a quoted number
	// into a json.Number, and neither is what was sent.
	// raw is one JSON value out of an object, so it is never empty.
	switch {
	case raw[0] == '"':
		var s string
		ok := json.Unmarshal(raw, &s) == nil
		return s, ok
	case raw[0] == '-' || (raw[0] >= '0' && raw[0] <= '9'):
		var n json.Number
		ok := json.Unmarshal(raw, &n) == nil
		return n.String(), ok
	}
	return "", false
}

// canonicalKey is the text a key object is stored and compared as.
func canonicalKey(key map[string]string) string {
	// A map of strings always marshals.
	out, _ := json.Marshal(key)
	return string(out)
}

// stored is the text for the link table's record column.
func (r recordRef) stored() string {
	if r.Key != nil {
		return canonicalKey(r.Key)
	}
	return r.ID
}

// splitStoredRecord reads the record column back: a key object only when the text is exactly what
// canonicalKey writes, so an ordinary id that happens to look like JSON is left an id unless it is
// byte for byte a canonical key object.
func splitStoredRecord(text string) (map[string]string, string) {
	if strings.HasPrefix(text, "{") {
		var key map[string]string
		if json.Unmarshal([]byte(text), &key) == nil && len(key) > 0 && canonicalKey(key) == text {
			return key, ""
		}
	}
	return nil, text
}

// setRecord fills the link's record from the stored text.
func (l *PreviewLink) setRecord(text string) {
	l.RecordKey, l.RecordID = splitStoredRecord(text)
}
