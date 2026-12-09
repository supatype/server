package modelhooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// versionsSuffix is what the schema engine appends to a model's table for its snapshot table.
const versionsSuffix = "_versions"

// ErrNoDraft means the caller cannot see a version to publish: there is none, or row level security
// hides it. Publishing would refuse in the database for the same reason, so the request carries on to
// the function rather than being answered here.
var ErrNoDraft = errors.New("no version to publish")

// DraftLoader reads the snapshot a publish would copy onto the live row.
//
// An interface so the middleware can be tested without a database, and so the read stays the
// caller's: an implementation must read as the request's own identity, never as the service role, or
// a caller could have a hook shown a draft they are not allowed to see.
type DraftLoader interface {
	// Load returns the snapshot's data for recordID: the version named, else the newest.
	Load(req *http.Request, table string, ref RecordRef, version *int) (json.RawMessage, error)
}

// RecordRef names the record a draft belongs to: ID for a model with a one-field key, Key (by key
// column) for a model with several.
type RecordRef struct {
	ID  string
	Key map[string]string
}

// PostgRESTDrafts is a DraftLoader that reads the model's snapshot table through PostgREST.
type PostgRESTDrafts struct {
	restBase  func(*http.Request) string
	schemaFor func(*http.Request) string
	client    Doer
}

// NewPostgRESTDrafts builds a loader. A nil client means a default with a timeout.
func NewPostgRESTDrafts(restBase, schemaFor func(*http.Request) string, client Doer) *PostgRESTDrafts {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &PostgRESTDrafts{restBase: restBase, schemaFor: schemaFor, client: client}
}

// snapshotFilter is the filter that selects the record's snapshots: record_id for a one-field key, and
// record_<column> for every key column of a several-field one, so no filter ever names fewer columns
// than the key has.
func (r RecordRef) snapshotFilter() (url.Values, error) {
	if r.Key == nil {
		return url.Values{"record_id": {"eq." + r.ID}}, nil
	}
	if len(r.Key) == 0 {
		return nil, errors.New("no key to read the draft by")
	}
	q := url.Values{}
	for column, value := range r.Key {
		q.Set("record_"+column, "eq."+value)
	}
	return q, nil
}

// snapshotRows is what the snapshot read answers with.
type snapshotRows []struct {
	Data json.RawMessage `json:"data"`
}

// Load reads the snapshot as the caller: their bearer token, so the snapshot table's own policy
// decides what they may see, as it does for the publish function that reads the same row.
func (d *PostgRESTDrafts) Load(req *http.Request, table string, ref RecordRef, version *int) (json.RawMessage, error) {
	base := strings.TrimRight(d.restBase(req), "/")
	if base == "" {
		return nil, errors.New("no PostgREST URL")
	}
	q, err := ref.snapshotFilter()
	if err != nil {
		return nil, err
	}
	q.Set("select", "data")
	if version != nil {
		q.Set("version", "eq."+strconv.Itoa(*version))
	} else {
		q.Set("order", "version.desc")
	}
	q.Set("limit", "1")

	fetch, err := http.NewRequestWithContext(req.Context(), http.MethodGet, base+"/"+url.PathEscape(table+versionsSuffix)+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	fetch.Header.Set("Accept", "application/json")
	if token := bearerToken(req); token != "" {
		fetch.Header.Set("Authorization", "Bearer "+token)
	}
	if d.schemaFor != nil {
		if schema := d.schemaFor(req); schema != "" {
			fetch.Header.Set("Accept-Profile", schema)
		}
	}
	res, err := d.client.Do(fetch)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, postgrestError(res.StatusCode, raw)
	}
	if int64(len(raw)) > MaxBodyBytes {
		return nil, errors.New("the draft is larger than a hook can be shown")
	}
	var rows snapshotRows
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("reading the draft: %w", err)
	}
	if len(rows) == 0 {
		return nil, ErrNoDraft
	}
	return rows[0].Data, nil
}
