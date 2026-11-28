package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"

	"github.com/supatype/server/internal/proxy"
)

// modelsPath is the gateway's read-only model summary: the `models` map of the
// route manifest the project last pushed, as a JSON object of model name to
// proxy.ModelMeta, `{}` when there is none.
const modelsPath = "/studio/models"

var errNoSchemaUpstream = errors.New("this service has no gateway to read the schema from")

// GatewaySchemaSource reads a project's models from its gateway, as the
// verified caller, with the caller's token and tenant headers. The service
// keeps no copy beyond the short-lived Cache, when one is set, so a push shows up on the next call
// with no Cache and within its TTL with one.
type GatewaySchemaSource struct {
	Upstream Upstream
	// Cache, when set, reuses a caller's answer for its TTL. Nil asks the gateway every time.
	Cache *ModelsCache
}

// Models lists the project's models, ordered by name.
func (s GatewaySchemaSource) Models(ctx context.Context, c Caller) ([]ModelSummary, error) {
	models, err := s.fetch(ctx, c)
	if err != nil {
		return nil, err
	}
	out := make([]ModelSummary, 0, len(models))
	for name, meta := range models {
		out = append(out, summaryOf(name, meta))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Model returns one model with its fields, or ErrModelNotFound.
func (s GatewaySchemaSource) Model(ctx context.Context, c Caller, name string) (ModelDetail, error) {
	models, err := s.fetch(ctx, c)
	if err != nil {
		return ModelDetail{}, err
	}
	meta, ok := models[name]
	if !ok {
		return ModelDetail{}, ErrModelNotFound
	}
	return detailOf(name, meta), nil
}

func (s GatewaySchemaSource) fetch(ctx context.Context, c Caller) (map[string]proxy.ModelMeta, error) {
	if s.Upstream == nil {
		return nil, errNoSchemaUpstream
	}
	if s.Cache != nil {
		if models, ok := s.Cache.get(c); ok {
			return models, nil
		}
	}
	models, err := s.download(ctx, c)
	if err == nil && s.Cache != nil {
		s.Cache.put(c, models)
	}
	return models, err
}

func (s GatewaySchemaSource) download(ctx context.Context, c Caller) (map[string]proxy.ModelMeta, error) {
	resp, err := s.Upstream.Do(ctx, UpstreamRequest{
		Gateway: c.Gateway, TenantHeaders: c.TenantHeaders, Token: c.Token,
		Method: http.MethodGet, Path: modelsPath,
	})
	if err != nil {
		if down := gatewayDown(err); down != nil {
			return nil, down
		}
		return nil, fmt.Errorf("read the project's models: %s", redact(err.Error(), c.Token))
	}
	if resp.Status != http.StatusOK {
		return nil, fmt.Errorf("read the project's models: the gateway answered %d", resp.Status)
	}
	models := map[string]proxy.ModelMeta{}
	if err := json.Unmarshal(resp.Body, &models); err != nil {
		return nil, fmt.Errorf("read the project's models: unreadable answer: %w", err)
	}
	return models, nil
}

func summaryOf(name string, meta proxy.ModelMeta) ModelSummary {
	return ModelSummary{Name: name, Label: meta.Label, Versions: meta.Versions, Drafts: meta.Drafts}
}

func detailOf(name string, meta proxy.ModelMeta) ModelDetail {
	fields := make([]FieldSummary, 0, len(meta.Fields))
	for _, f := range meta.Fields {
		fields = append(fields, FieldSummary{Name: f.Name, Type: f.Type, Required: f.Required})
	}
	return ModelDetail{
		ModelSummary: summaryOf(name, meta),
		Table:        meta.TableName(name),
		PrimaryKey:   meta.KeyColumn(),
		Fields:       fields,
	}
}
