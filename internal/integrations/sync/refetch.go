package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/supatype/server/internal/integrations/connections"
	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
)

// Caller sends a request to the outside service through a tenant's connection key and pacing.
// *pacing.Client is the real one.
type Caller interface {
	Do(ctx context.Context, integration, tenant string, req spec.RequestSpec, vars map[string]string) (*pacing.Response, error)
}

var (
	errNoRefetch     = errors.New("the integration's tenant is not covered by the signature, so the model needs a refetch")
	errNoCaller      = errors.New("no client for the outside service is available")
	errRefetchAnswer = errors.New("the refetch answer has nothing at the declared path")
)

// refetched is what the outside service returned for one id: the record, or gone.
type refetched struct {
	object any
	gone   bool
}

// refetch reads one record by id through the tenant's connection. A 404 or 410, or a null record,
// means the record is gone. A failure to reach the service, a missing key, a 429 or a 5xx is a
// failure the worker retries; nothing is saved from the event body in its place.
func (p *Processor) refetch(ctx context.Context, integration, tenant string, src spec.Source, id string) (refetched, error) {
	return refetchRecord(ctx, p.cfg.Caller, integration, tenant, src, id)
}

// refetchRecord is refetch over any caller: the event processor uses it for an unsigned event and the
// weekly sweep uses it to confirm a row the listing did not show before it deletes it.
func refetchRecord(ctx context.Context, caller Caller, integration, tenant string, src spec.Source, id string) (refetched, error) {
	if src.Refetch == nil {
		return refetched{}, permanent(errNoRefetch)
	}
	if caller == nil {
		return refetched{}, errNoCaller
	}
	res, err := caller.Do(ctx, integration, tenant, src.Refetch.Request, map[string]string{spec.VarID: id})
	if err != nil {
		return refetched{}, fetchFailure(err)
	}
	switch {
	case res.Status == http.StatusNotFound || res.Status == http.StatusGone:
		return refetched{gone: true}, nil
	case res.Status == http.StatusTooManyRequests:
		return refetched{}, retryAfter(fmt.Errorf("the outside service answered %d", res.Status), res.Header.Get("Retry-After"))
	case res.Status < 200 || res.Status > 299:
		return refetched{}, fmt.Errorf("the outside service answered %d", res.Status)
	}
	return readRefetch(src.Refetch, res.Body)
}

// readRefetch finds the record in an answer body.
func readRefetch(rf *spec.Refetch, body []byte) (refetched, error) {
	var doc any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return refetched{}, errors.New("the refetch answer is not JSON")
	}
	obj, ok := spec.Get(doc, rf.At)
	switch {
	case !ok:
		return refetched{}, errRefetchAnswer
	case obj == nil:
		return refetched{gone: true}, nil
	}
	return refetched{object: obj}, nil
}

// fetchFailure sorts a failure to call the service: a connection that was removed or an integration
// with no connection settings can never work, the rest may clear.
func fetchFailure(err error) error {
	if errors.Is(err, connections.ErrRemoved) || errors.Is(err, connections.ErrNotConfigured) {
		return permanent(err)
	}
	return err
}

// shapedSource is the source as it reads a refetched record: the refetch's own shape replaces the
// id path, the version path and the column map, because the outside service answers a refetch in a
// different shape than it sends an event.
func shapedSource(src spec.Source) spec.Source {
	return shapedBy(src, src.Refetch.Shape)
}

// shapedBy is the source as a list or refetch answer reads it, under the shape that answer declares.
// No shape leaves the source as it is.
func shapedBy(src spec.Source, sh *spec.ShapeSpec) spec.Source {
	if sh == nil {
		return src
	}
	out := src
	if sh.ID != "" {
		out.ID = sh.ID
	}
	if len(sh.Map) > 0 {
		out.Map = sh.Map
	}
	if sh.Version != "" {
		out.Version = &spec.Version{Path: sh.Version}
	}
	out.Children = shapedChildren(src.Children, sh.Children)
	return out
}

// retryAfter makes a failure that asks to wait at least the seconds the answer named.
func retryAfter(err error, header string) error {
	secs, perr := strconv.Atoi(header)
	if perr != nil || secs <= 0 {
		return err
	}
	return &waitError{err: err, wait: min(time.Duration(secs)*time.Second, maxBackoff)}
}

// waitError is a failure with a floor on the time before the next attempt.
type waitError struct {
	err  error
	wait time.Duration
}

func (e *waitError) Error() string { return e.err.Error() }
func (e *waitError) Unwrap() error { return e.err }

// shapedChildren is the source's children as a list or refetch answer reads them. A child the shape
// lists takes the shape's path, and its id and map when the shape gives them; every other child, and
// the list itself, is left as it is.
func shapedChildren(children []spec.Child, shaped map[string]spec.ShapeChild) []spec.Child {
	if len(shaped) == 0 {
		return children
	}
	out := make([]spec.Child, len(children))
	for i, child := range children {
		if sc, ok := shaped[child.Table]; ok {
			child.Path = sc.Path
			if sc.ID != "" {
				child.ID = sc.ID
			}
			if len(sc.Map) > 0 {
				child.Map = sc.Map
			}
		}
		out[i] = child
	}
	return out
}
