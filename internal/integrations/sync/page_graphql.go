package sync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
)

var (
	errBadPage       = errors.New("the answer is not JSON")
	errNoItems       = errors.New("the answer has no list at the declared items path")
	errNoPageInfo    = errors.New("the answer has no pageInfo at the declared path")
	errQueryErrors   = errors.New("the outside service reported errors for the query")
	errCursorStuck   = errors.New("the next page's cursor is missing or did not advance")
	errThrottled     = errors.New("the outside service answered 429")
	errStopped       = errors.New("the connection cannot be used until the owner signs in again")
	errNoFirstCopy   = errors.New("the model no longer declares a first copy")
	errPageStyle     = errors.New("the model's page style is not available in this server")
	errNoChanges     = errors.New("the model no longer declares changes")
	errChangesStyle  = errors.New("the model's changes style is not available in this server")
	errNoListVersion = errors.New("the model has a version column but its first copy names no version path")
)

// graphPage is one page of a cursor listing: its records, and where the next page starts.
type graphPage struct {
	items []any
	more  bool
	end   string
}

// listingCursor is the cursor a listing request carries: a single-object listing never has one.
func listingCursor(lst *spec.Listing, cursor string) string {
	if lst.Page.Style == spec.PageSingle {
		return ""
	}
	return cursor
}

// graphRequest is the listing's request with the cursor set in the variable the page style names.
// The first page sends whatever the definition put there. The request is copied: the manifest's own
// is shared and never changes.
func graphRequest(lst *spec.Listing, cursor string) spec.RequestSpec {
	req := lst.Request
	vars := make(map[string]json.RawMessage, len(req.Variables)+1)
	for k, v := range req.Variables {
		vars[k] = v
	}
	if cursor = listingCursor(lst, cursor); cursor != "" {
		raw, _ := json.Marshal(cursor) // a string always marshals
		vars[lst.Page.Variable] = raw
	}
	req.Variables = vars
	return req
}

// pageFromAnswer turns an answer into a page, or into the failure its status stands for: a refused
// key stops the tenant's copy, a server fault may clear, any other refusal never will.
func pageFromAnswer(res *pacing.Response, lst *spec.Listing) (graphPage, error) {
	switch {
	case res.Status == http.StatusUnauthorized:
		return graphPage{}, fmt.Errorf("%w: the outside service answered 401", errStopped)
	case res.Status >= 200 && res.Status <= 299:
		return parseGraphPage(res.Body, lst)
	case res.Status >= 500:
		return graphPage{}, fmt.Errorf("the outside service answered %d", res.Status)
	}
	return graphPage{}, permanent(fmt.Errorf("the outside service answered %d", res.Status))
}

// parseGraphPage reads the records and the page info from an answer body. A body with query errors
// and no list may be a throttle, so it is retried; a list that is not there otherwise is a mistake in
// the definition.
func parseGraphPage(body []byte, lst *spec.Listing) (graphPage, error) {
	var doc any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return graphPage{}, permanent(errBadPage)
	}
	if lst.Page.Style == spec.PageSingle {
		return parseSingleItem(doc, lst)
	}
	raw, ok := spec.Get(doc, lst.Items)
	if !ok || raw == nil {
		return graphPage{}, missingItems(doc)
	}
	items, ok := raw.([]any)
	if !ok {
		return graphPage{}, permanent(errNoItems)
	}
	info, ok := spec.Get(doc, lst.Page.PageInfo)
	fields, isObject := info.(map[string]any)
	if !ok || !isObject {
		return graphPage{}, permanent(errNoPageInfo)
	}
	more, _ := fields["hasNextPage"].(bool)
	end, _ := fields["endCursor"].(string)
	return graphPage{items: items, more: more, end: end}, nil
}

// parseSingleItem reads the one object a single-object listing holds at its items path as a
// one-record page with nothing after it.
func parseSingleItem(doc any, lst *spec.Listing) (graphPage, error) {
	raw, ok := spec.Get(doc, lst.Items)
	if !ok || raw == nil {
		return graphPage{}, missingItems(doc)
	}
	item, ok := raw.(map[string]any)
	if !ok {
		return graphPage{}, permanent(errNoItems)
	}
	return graphPage{items: []any{item}}, nil
}

func missingItems(doc any) error {
	if errs, ok := spec.Get(doc, "errors"); ok && errs != nil {
		return errQueryErrors
	}
	return permanent(errNoItems)
}
