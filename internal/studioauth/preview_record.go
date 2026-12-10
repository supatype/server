package studioauth

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/supatype/server/internal/recordkey"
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
	switch err := recordkey.Choose(id != "", len(key) > 0); {
	case errors.Is(err, recordkey.ErrBoth):
		return recordRef{}, errBothRecordForms
	case errors.Is(err, recordkey.ErrNeither):
		return recordRef{}, errNoRecordForm
	case id != "":
		return recordRef{ID: id}, nil
	}
	parts, err := recordkey.Parse(key)
	if err != nil {
		return recordRef{}, errRecordKeyShape
	}
	return recordRef{Key: parts}, nil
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

// recordOrRefuse is the record a request names, or false when it did not name one this server can use,
// in which case the 400 has been written. A request needs a model too; none says what a missing
// record or model is called.
func recordOrRefuse(w http.ResponseWriter, model, id string, key json.RawMessage, none string) (recordRef, bool) {
	ref, err := parseRecordRef(id, key)
	switch {
	case errors.Is(err, errNoRecordForm), err == nil && strings.TrimSpace(model) == "":
		WriteErrorBody(w, http.StatusBadRequest, none)
	case err != nil:
		WriteErrorBody(w, http.StatusBadRequest, err.Error())
	default:
		return ref, true
	}
	return recordRef{}, false
}
