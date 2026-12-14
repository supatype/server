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

func TestQueryErrorsWithNoListMayBeAThrottleButAMissingListIsAMistake(t *testing.T) {
	lst := &spec.Listing{Items: "data.items", Page: spec.PageSpec{PageInfo: "data.page"}}
	if _, err := parseGraphPage([]byte(`{"errors":[{"message":"slow down"}]}`), lst); !errors.Is(err, errQueryErrors) || isPermanent(err) {
		t.Errorf("errors = %v", err)
	}
	if _, err := parseGraphPage([]byte(`{"data":{"items":null}}`), lst); !isPermanent(err) {
		t.Errorf("null list = %v", err)
	}
}
