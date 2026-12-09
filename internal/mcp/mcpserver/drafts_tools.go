package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
)

// versionColumns are the columns of a version's history row an agent needs. The
// row's data column is left out: it is the whole record and makes a long
// history too large to read.
const versionColumns = "id,version,status,created_at,created_by,published_locales,scheduled_locales"

// recordParams is the body of the publishing functions that act on one record.
type recordParams struct {
	ModelTable string   `json:"model_table"`
	RecordID   string   `json:"record_id"`
	Version    *int     `json:"version,omitempty"`
	Locales    []string `json:"locales,omitempty"`
}

type draftParams struct {
	ModelTable string          `json:"model_table"`
	RecordID   string          `json:"record_id"`
	Data       json.RawMessage `json:"data"`
}

// saveDraft saves a new draft of a record. The live row does not change.
func saveDraft(ctx context.Context, g gateway, m ModelDetail, k recordKey, values json.RawMessage) (createOutput, error) {
	if err := requireSingleKey(m); err != nil {
		return createOutput{}, err
	}
	if _, err := keyQuery(m, k); err != nil {
		return createOutput{}, err
	}
	if _, err := g.rpc(ctx, "create_draft", draftParams{ModelTable: m.Table, RecordID: k.ID, Data: values}); err != nil {
		return createOutput{}, err
	}
	idJSON, err := json.Marshal(k.ID)
	return createOutput{
		RecordID: idJSON, Status: "draft",
		Note: "Saved as a draft. The live record is unchanged until you call publish.",
	}, err
}

type saveDraftInput struct {
	modelRef
	ID     string          `json:"id" jsonschema:"the record's key, the value of the model's primaryKey column (see describe_model)"`
	Values json.RawMessage `json:"values" jsonschema:"the fields to write, as a JSON object of field name to value"`
	elevation
}

func addSaveDraft(r registrar) {
	register(r, toolDef[saveDraftInput, createOutput]{
		name:        "save_draft",
		title:       "Save a draft",
		description: "Save a new draft of a record on a model that keeps drafts. The live record does not change until publish is called.",
		hints:       annotations(false, false),
		op:          OpWrite,
		elevated:    func(in saveDraftInput) *bool { return in.Elevated },
		in:          shapes{"values": objectShape(descValues)},
		out:         shapes{"record_id": anyShape("the id of the record the draft was saved for")},
		run: func(ctx context.Context, c Caller, in saveDraftInput, mode string) (createOutput, error) {
			m, g, err := r.ts.open(ctx, c, mode, in.Model)
			if err != nil {
				return createOutput{}, err
			}
			if err := requireDrafts(m, "save_draft"); err != nil {
				return createOutput{}, err
			}
			if err := checkValues(in.Values); err != nil {
				return createOutput{}, err
			}
			return saveDraft(ctx, g, m, recordKey{ID: in.ID}, in.Values)
		},
	})
}

type publishInput struct {
	modelRef
	ID      string   `json:"id" jsonschema:"the record's key, the value of the model's primaryKey column (see describe_model)"`
	Version *int     `json:"version,omitempty" jsonschema:"the version number to publish, from list_versions. Default the latest draft"`
	Locales []string `json:"locales,omitempty" jsonschema:"the locales to publish. Default all"`
	elevation
}

type publishOutput struct {
	Result json.RawMessage `json:"result,omitempty"`
	Note   string          `json:"note"`
}

func addPublish(r registrar) {
	register(r, toolDef[publishInput, publishOutput]{
		name:        "publish",
		title:       "Publish a record",
		description: "Publish a record of a model that keeps drafts, making a version live. Pass version to publish a specific one, and locales to publish only some locales.",
		hints:       annotations(false, false),
		op:          OpWrite,
		elevated:    func(in publishInput) *bool { return in.Elevated },
		out:         shapes{"result": anyShape("what the gateway answered, when it answered anything")},
		run: func(ctx context.Context, c Caller, in publishInput, mode string) (publishOutput, error) {
			return publishing(ctx, r.ts, c, mode, "publish", in.Model, recordParams{RecordID: in.ID, Version: in.Version, Locales: in.Locales})
		},
	})
}

type unpublishInput struct {
	modelRef
	ID      string   `json:"id" jsonschema:"the record's key, the value of the model's primaryKey column (see describe_model)"`
	Locales []string `json:"locales,omitempty" jsonschema:"the locales to unpublish. Default all"`
	elevation
}

func addUnpublish(r registrar) {
	register(r, toolDef[unpublishInput, publishOutput]{
		name:        "unpublish",
		title:       "Unpublish a record",
		description: "Take a record of a model that keeps drafts out of publication, so it stops being served live. Pass locales to unpublish only some locales.",
		hints:       annotations(false, true),
		op:          OpWrite,
		elevated:    func(in unpublishInput) *bool { return in.Elevated },
		out:         shapes{"result": anyShape("what the gateway answered, when it answered anything")},
		run: func(ctx context.Context, c Caller, in unpublishInput, mode string) (publishOutput, error) {
			return publishing(ctx, r.ts, c, mode, "unpublish", in.Model, recordParams{RecordID: in.ID, Locales: in.Locales})
		},
	})
}

// publishing runs publish or unpublish, which differ only in the function name.
func publishing(ctx context.Context, ts toolSet, c Caller, mode, fn, model string, p recordParams) (publishOutput, error) {
	m, g, err := ts.open(ctx, c, mode, model)
	if err != nil {
		return publishOutput{}, err
	}
	if err := requireDrafts(m, fn); err != nil {
		return publishOutput{}, err
	}
	if err := requireSingleKey(m); err != nil {
		return publishOutput{}, err
	}
	if _, err := keyQuery(m, recordKey{ID: p.RecordID}); err != nil {
		return publishOutput{}, err
	}
	p.ModelTable = m.Table
	resp, err := g.rpc(ctx, fn, p)
	if err != nil {
		return publishOutput{}, err
	}
	out := publishOutput{Note: "Done: " + fn + " " + p.RecordID + "."}
	if json.Valid(resp.Body) {
		out.Result = resp.Body
	}
	return out, nil
}

type previewLinkInput struct {
	modelRef
	ID  string `json:"id" jsonschema:"the record's key, the value of the model's primaryKey column (see describe_model)"`
	TTL int    `json:"ttl,omitempty" jsonschema:"seconds the link stays valid. Omit for the project default"`
	elevation
}

type previewOutput struct {
	Link json.RawMessage `json:"link,omitempty"`
}

// previewRequest is the body the gateway's preview API takes.
type previewRequest struct {
	Model    string `json:"model"`
	RecordID string `json:"recordId"`
	Scope    string `json:"scope"`
	TTL      int    `json:"ttl,omitempty"`
}

func addPreviewLink(r registrar) {
	register(r, toolDef[previewLinkInput, previewOutput]{
		name:        "preview_link",
		title:       "Create a preview link",
		description: "Create a link that lets someone without an account read the draft of one record. The answer holds the link's code, which is shown only once.",
		hints:       annotations(false, false),
		op:          OpWrite,
		elevated:    func(in previewLinkInput) *bool { return in.Elevated },
		out:         shapes{"link": objectShape("the link: its code, id, expiresAt and scope")},
		run: func(ctx context.Context, c Caller, in previewLinkInput, mode string) (previewOutput, error) {
			m, g, err := r.ts.open(ctx, c, mode, in.Model)
			if err != nil {
				return previewOutput{}, err
			}
			if err := requireDrafts(m, "preview_link"); err != nil {
				return previewOutput{}, err
			}
			if err := requireSingleKey(m); err != nil {
				return previewOutput{}, err
			}
			if in.TTL < 0 {
				return previewOutput{}, errors.New("ttl must be 0 or more")
			}
			req := previewRequest{Model: m.Table, RecordID: in.ID, Scope: "record", TTL: in.TTL}
			resp, err := g.direct(ctx, http.MethodPost, previewPath, req)
			return previewOutput{Link: resp.Body}, err
		},
	})
}

type listVersionsInput struct {
	modelRef
	ID string `json:"id" jsonschema:"the record's key, the value of the model's primaryKey column (see describe_model)"`
	elevation
}

type versionsOutput struct {
	Versions json.RawMessage `json:"versions,omitempty"`
}

func addListVersions(r registrar) {
	register(r, toolDef[listVersionsInput, versionsOutput]{
		name:        "list_versions",
		title:       "List versions",
		description: "List the version history of a record on a model that keeps drafts, newest first, with each version's status (draft or published) and locales.",
		hints:       annotations(true, false),
		op:          OpRead,
		elevated:    func(in listVersionsInput) *bool { return in.Elevated },
		out:         shapes{"versions": arrayShape("the versions, newest first")},
		run: func(ctx context.Context, c Caller, in listVersionsInput, mode string) (versionsOutput, error) {
			m, g, err := r.ts.open(ctx, c, mode, in.Model)
			if err != nil {
				return versionsOutput{}, err
			}
			if err := requireDrafts(m, "list_versions"); err != nil {
				return versionsOutput{}, err
			}
			if err := requireSingleKey(m); err != nil {
				return versionsOutput{}, err
			}
			if _, err := keyQuery(m, recordKey{ID: in.ID}); err != nil {
				return versionsOutput{}, err
			}
			q := url.Values{"record_id": {"eq." + in.ID}, "order": {"version.desc"}, "select": {versionColumns}}
			resp, err := g.table(ctx, http.MethodGet, versionsTable(m.Table), q, nil, nil)
			return versionsOutput{Versions: resp.Body}, err
		},
	})
}
