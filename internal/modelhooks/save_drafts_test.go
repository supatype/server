package modelhooks

import (
	"net/http"
	"strings"
	"testing"
)

const (
	savePath    = "/rpc/save_drafts"
	savePublish = `{"model_table":"posts","record_ids":["p1"],"data":{"title":"x"},"publish":true}`
	saveOnly    = `{"model_table":"posts","record_ids":["p1"],"data":{"title":"x"}}`
)

func checkedValidators() map[string]TableValidatorsView {
	return map[string]TableValidatorsView{"posts": {"title": HookConfigEntry{Function: "check_title"}}}
}

func TestSaveDraftsThatPublishIsRefusedWhenTheModelHasHooks(t *testing.T) {
	cases := map[string]publishOpts{
		"before hook": {hooks: beforeHooks("moderate")},
		"validator":   {validators: checkedValidators()},
	}
	bodies := map[string]string{
		"true":         savePublish,
		"string true":  `{"model_table":"posts","record_ids":["p1"],"data":{},"publish":"true"}`,
		"postgres yes": `{"model_table":"posts","record_ids":["p1"],"data":{},"publish":"YES"}`,
		"postgres on":  `{"model_table":"posts","record_ids":["p1"],"data":{},"publish":"on"}`,
		"number one":   `{"model_table":"posts","record_ids":["p1"],"data":{},"publish":1}`,
		"short t":      `{"model_table":"posts","record_ids":["p1"],"data":{},"publish":"t"}`,
	}
	for name, o := range cases {
		for bname, body := range bodies {
			t.Run(name+"/"+bname, func(t *testing.T) {
				s := newPublishStack(t, o)
				status, msg := s.publish(t, savePath, "supatype", body)
				if status != http.StatusUnprocessableEntity {
					t.Fatalf("status = %d %q, want 422", status, msg)
				}
				if !strings.Contains(msg, "Save the draft") || !strings.Contains(msg, "publish it separately") {
					t.Fatalf("message does not say what to do: %q", msg)
				}
				if calls, _ := s.upstream(); calls != 0 {
					t.Fatal("a refused save-and-publish still reached the database")
				}
			})
		}
	}
}

func TestSaveDraftsPassesThroughWhenNothingNeedsChecking(t *testing.T) {
	cases := map[string]struct {
		o       publishOpts
		profile string
		body    string
	}{
		"no publish, hooked":         {publishOpts{hooks: beforeHooks("moderate")}, "supatype", saveOnly},
		"publish false, hooked":      {publishOpts{hooks: beforeHooks("moderate")}, "supatype", `{"model_table":"posts","record_ids":["p1"],"data":{},"publish":false}`},
		"publish null, validated":    {publishOpts{validators: checkedValidators()}, "supatype", `{"model_table":"posts","record_ids":["p1"],"data":{},"publish":null}`},
		"publish, no hooks":          {publishOpts{}, "supatype", savePublish},
		"publish, other model hooks": {publishOpts{hooks: map[string]TableHooksView{"comments": beforeHooks("m")["posts"]}}, "supatype", savePublish},
		"publish, other profile":     {publishOpts{hooks: beforeHooks("moderate")}, "app", savePublish},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newPublishStack(t, c.o)
			status, _ := s.publish(t, savePath, c.profile, c.body)
			if status != http.StatusOK {
				t.Fatalf("status = %d, want the call passed through", status)
			}
			if calls, body := s.upstream(); calls != 1 || body != c.body {
				t.Fatalf("upstream calls=%d body=%q, want the untouched body once", calls, body)
			}
		})
	}
}
