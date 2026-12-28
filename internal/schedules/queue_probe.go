package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/supatype/server/internal/workerauth"
)

// probeTimeout bounds asking a worker what it serves.
const probeTimeout = 5 * time.Second

// Probe asks the worker that serves function for its list of functions, which the worker answers
// itself, so no user code runs. A worker that answers without such a list is taken to have it.
func (f *FunctionInvoker) Probe(ctx context.Context, function string) error {
	target, err := f.Resolve(function)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	list := strings.TrimSuffix(target, url.PathEscape(function)) + "_functions"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, list, nil)
	if err != nil {
		return fmt.Errorf("asking the functions worker: %w", err)
	}
	workerauth.Sign(req, f.WorkerSecret)
	resp, err := f.client(true).Do(req)
	if err != nil {
		return fmt.Errorf("the functions worker did not answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fmt.Errorf("the functions worker answered %d", resp.StatusCode)
	case http.StatusOK:
		return listed(resp.Body, function)
	}
	return nil
}

// listed is an error when body is a worker's list of functions without this one.
func listed(body io.Reader, function string) error {
	var list struct {
		Data []listedFunction `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxAnswer)).Decode(&list); err != nil || list.Data == nil {
		return nil
	}
	if slices.Contains(list.Data, listedFunction{Name: function}) {
		return nil
	}
	return errors.New("the functions worker has no function " + function)
}

// listedFunction is one entry of that list, as far as it is read.
type listedFunction struct {
	Name string `json:"name"`
}
