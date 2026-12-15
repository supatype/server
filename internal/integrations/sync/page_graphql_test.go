package sync

import (
	"errors"
	"net/http"
	"testing"

	"github.com/supatype/server/internal/integrations/pacing"
	"github.com/supatype/server/internal/integrations/spec"
)

func TestTheCursorGoesInTheNamedVariableOnACopyOfTheRequest(t *testing.T) {
	lst := listSource().FirstCopy
	req := graphRequest(lst, "c9")
	if string(req.Variables["after"]) != `"c9"` || string(req.Variables["first"]) != "50" {
		t.Errorf("variables = %v", req.Variables)
	}
	if _, set := lst.Request.Variables["after"]; set {
		t.Error("the manifest's own request must not change")
	}
	if first := graphRequest(lst, ""); len(first.Variables) != 1 {
		t.Errorf("the first page sends only what the definition put there: %v", first.Variables)
	}
}

func TestAGraphPageReadsItsRecordsAndWhereTheNextStarts(t *testing.T) {
	lst := listSource().FirstCopy
	page, err := parseGraphPage([]byte(listBody(true, "c1", "a", "b")), lst)
	if err != nil || len(page.items) != 2 || !page.more || page.end != "c1" {
		t.Fatalf("page = %+v, %v", page, err)
	}
	last, err := parseGraphPage([]byte(listBody(false, "", "a")), lst)
	if err != nil || last.more || last.end != "" {
		t.Errorf("last = %+v, %v", last, err)
	}
}

func TestAGraphAnswerIsSortedByItsStatus(t *testing.T) {
	lst := listSource().FirstCopy
	res := func(status int, body string) *pacing.Response {
		return &pacing.Response{Status: status, Header: http.Header{}, Body: []byte(body)}
	}
	if _, err := pageFromAnswer(res(401, ""), lst); !errors.Is(err, errStopped) {
		t.Errorf("401 = %v, want a stop", err)
	}
	if _, err := pageFromAnswer(res(502, ""), lst); err == nil || isPermanent(err) {
		t.Errorf("502 = %v, want a failure that may clear", err)
	}
	if _, err := pageFromAnswer(res(403, ""), lst); !isPermanent(err) {
		t.Errorf("403 = %v, want a failure no retry cures", err)
	}
	if _, err := pageFromAnswer(res(200, listBody(false, "", "a")), lst); err != nil {
		t.Errorf("200 = %v", err)
	}
}

func TestASingleObjectListingReadsOneItemAndNeverPages(t *testing.T) {
	lst := &spec.Listing{Items: "data.account", Page: spec.PageSpec{Style: spec.PageSingle}}
	page, err := parseGraphPage([]byte(`{"data":{"account":{"id":"a","total":5}}}`), lst)
	if err != nil || len(page.items) != 1 || page.more || page.end != "" {
		t.Fatalf("page = %+v, %v", page, err)
	}
	if item, ok := page.items[0].(map[string]any); !ok || item["id"] != "a" {
		t.Errorf("item = %#v", page.items[0])
	}
	if req := graphRequest(lst, "c9"); len(req.Variables) != 0 {
		t.Errorf("variables = %v, want no cursor variable", req.Variables)
	}
	if vars := cursorVars(lst, "c9"); len(vars) != 0 {
		t.Errorf("placeholder vars = %v, want no cursor variable", vars)
	}
}

func TestASingleObjectListingRefusesAMissingOrWrongTypeObject(t *testing.T) {
	lst := &spec.Listing{Items: "data.account", Page: spec.PageSpec{Style: spec.PageSingle}}
	for name, body := range map[string]string{
		"missing":  `{"data":{}}`,
		"null":     `{"data":{"account":null}}`,
		"array":    `{"data":{"account":[]}}`,
		"scalar":   `{"data":{"account":"nope"}}`,
		"no data":  `{}`,
		"bad root": `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseGraphPage([]byte(body), lst)
			if !errors.Is(err, errNoItems) || !isPermanent(err) {
				t.Errorf("err = %v, want a permanent source-shape failure", err)
			}
		})
	}
	if _, err := parseGraphPage([]byte(`{"errors":[{"message":"slow down"}]}`), lst); !errors.Is(err, errQueryErrors) || isPermanent(err) {
		t.Errorf("errors = %v, want a retryable query error", err)
	}
}

func TestQueryErrorsWithNoListMayBeAThrottleButAMissingListIsAMistake(t *testing.T) {
	lst := &spec.Listing{Items: "data.items", Page: spec.PageSpec{PageInfo: "data.page"}}
	if _, err := parseGraphPage([]byte(`{"errors":[{"message":"slow down"}]}`), lst); !errors.Is(err, errQueryErrors) || isPermanent(err) {
		t.Errorf("errors = %v", err)
	}
	if _, err := parseGraphPage([]byte(`{"data":{"items":null}}`), lst); !isPermanent(err) {
		t.Errorf("null list = %v", err)
	}
}
