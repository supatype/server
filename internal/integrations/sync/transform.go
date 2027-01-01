package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/supatype/server/internal/integrations/spec"
	"github.com/supatype/server/internal/integrations/store"
	"github.com/supatype/server/internal/modelhooks"
)

// HookCaller runs a model hook function: the escape hatch for an event the declared map cannot
// express. It is the one way this package reaches user code.
type HookCaller interface {
	Call(ctx context.Context, function string, payload []byte) (HookAnswer, error)
}

// HookAnswer is what a hook returned. Rows is the JSON list of rows it chose to save, empty when it
// answered "carry on unchanged".
type HookAnswer struct {
	Rows json.RawMessage
}

// HookRefusal is a hook saying no, with the reason it gave for a person to read. It is an
// ErrHookRejected.
type HookRefusal struct {
	Function string
	Status   int
	Message  string
}

func (e *HookRefusal) Error() string {
	return fmt.Sprintf("%s: hook %s answered %d", ErrHookRejected, e.Function, e.Status)
}

// Is makes errors.Is(err, ErrHookRejected) hold.
func (e *HookRefusal) Is(target error) bool { return target == ErrHookRejected }

// hookMessage is the message of a refusal body, empty when it has none.
func hookMessage(body []byte) string {
	var said struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &said)
	return said.Message
}

// ErrHookRejected is a hook refusing an event (a 4xx). Trying again will not change its mind.
var ErrHookRejected = errors.New("the hook rejected the event")

var (
	errNoHooks       = errors.New("no hook runner is available")
	errHookColumn    = errors.New("the hook returned a column the source does not declare")
	errHookTenant    = errors.New("the hook returned the tenant column, which only the event may set")
	errHookRowsShape = errors.New("the hook's rows are not a list of objects")
)

// DefaultHookTimeoutMs is how long a hook may take when it is called for an event. Events are
// processed in the background, so it is longer than a request path hook's.
const DefaultHookTimeoutMs = 10_000

// DispatcherCaller is the HookCaller built on the model hook dispatcher the after hooks use.
type DispatcherCaller struct {
	Dispatcher *modelhooks.Dispatcher
	// Resolve turns a hook function name into the URL to call.
	Resolve   func(function string) (string, error)
	TimeoutMs int
}

// Call sends payload to the function and reads the verdict: no content or an empty object is "carry
// on", a rows answer replaces the row, a 4xx rejects, anything else is the hook being unavailable.
func (d DispatcherCaller) Call(ctx context.Context, function string, payload []byte) (HookAnswer, error) {
	url, err := d.Resolve(function)
	if err != nil {
		return HookAnswer{}, fmt.Errorf("hook %s cannot be reached: %w", function, err)
	}
	timeout := d.TimeoutMs
	if timeout <= 0 {
		timeout = DefaultHookTimeoutMs
	}
	out := d.Dispatcher.Call(ctx, url, "integration.event", modelhooks.HookConfigView{TimeoutMs: timeout}, payload, 0)
	switch out.Kind {
	case modelhooks.OutcomeProceed:
		return HookAnswer{}, nil
	case modelhooks.OutcomeReplace:
		return HookAnswer{Rows: out.Body}, nil
	case modelhooks.OutcomeReject:
		return HookAnswer{}, &HookRefusal{Function: function, Status: out.Status, Message: hookMessage(out.Body)}
	}
	return HookAnswer{}, fmt.Errorf("hook %s did not answer", function)
}

// hookPayload is what a hook receives. It names the event and carries the record; the key of the
// connection and the request headers are never in it.
type hookPayload struct {
	Integration string `json:"integration"`
	Table       string `json:"table,omitempty"`
	Tenant      string `json:"tenant"`
	Topic       string `json:"topic"`
	EventID     string `json:"eventId"`
	Object      any    `json:"object"`
}

func (p *Processor) callHook(ctx context.Context, function string, payload hookPayload) (HookAnswer, error) {
	if p.cfg.Hooks == nil {
		return HookAnswer{}, errNoHooks
	}
	// The payload holds only strings and a value decoded from JSON, which always marshals.
	raw, _ := json.Marshal(payload)
	ans, err := p.cfg.Hooks.Call(ctx, function, raw)
	if errors.Is(err, ErrHookRejected) {
		return ans, permanent(err)
	}
	return ans, err
}

// transformRows runs a source's transform hook. The hook sees the record and answers the rows to
// save. No answer keeps the mapped row; an empty list saves nothing. A row may name only columns the
// source declares, and never the tenant column, which comes from the verified event alone.
func (p *Processor) transformRows(ctx context.Context, ev store.Event, table string, src spec.Source, in Incoming, base Row) ([]Row, error) {
	if src.Transform == "" {
		return []Row{base}, nil
	}
	ans, err := p.callHook(ctx, src.Transform, hookPayload{
		Integration: ev.Integration, Table: table, Tenant: in.Tenant, Topic: ev.Topic, EventID: ev.EventID, Object: in.Object,
	})
	if err != nil {
		return nil, err
	}
	if trimmed := bytes.TrimSpace(ans.Rows); len(trimmed) == 0 || string(trimmed) == "null" {
		return []Row{base}, nil
	}
	return overlayRows(ans.Rows, base, src.Columns.Tenant)
}

func overlayRows(raw json.RawMessage, base Row, tenantCol string) ([]Row, error) {
	var list []map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&list); err != nil {
		return nil, permanent(errHookRowsShape)
	}
	rows := make([]Row, 0, len(list))
	for _, item := range list {
		row := make(Row, len(base))
		for col, v := range base {
			row[col] = v
		}
		for col, v := range item {
			if _, ok := base[col]; !ok {
				return nil, permanent(errHookColumn)
			}
			if col == tenantCol {
				return nil, permanent(errHookTenant)
			}
			row[col] = scalar(v)
		}
		rows = append(rows, row)
	}
	return rows, nil
}
