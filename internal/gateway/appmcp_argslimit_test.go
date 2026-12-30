package gateway

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
)

// manyRows is a call's arguments holding n rows of about 500 bytes each.
func manyRows(n int) string {
	row := `{"name":"` + strings.Repeat("a", 500) + `"}`
	return `{"free":[` + strings.TrimSuffix(strings.Repeat(row+",", n), ",") + `]}`
}

// A custom tool takes a record with 400 child rows, and the function gets all of it.
func TestACustomToolTakesArgumentsUpToTheLimit(t *testing.T) {
	r := newToolRig(t, nil)
	body := manyRows(400)
	if rec := r.callTool(t, "summarise_week", body); rec.Code != http.StatusOK {
		t.Fatalf("%d bytes of arguments: status %d %.200s", len(body), rec.Code, rec.Body)
	}
	if calls := r.worker.seen(); len(calls) != 1 || calls[0].body != body {
		t.Errorf("the function did not get the arguments as sent (%d calls)", len(calls))
	}
}

func TestACustomToolOverTheLimitIsToldTheLimit(t *testing.T) {
	r := newToolRig(t, nil)
	rec := r.callTool(t, "summarise_week", manyRows(2500))
	msg, _ := bodyOf(rec.Body.Bytes())["message"].(string)
	if rec.Code != http.StatusBadRequest || !strings.Contains(msg, strconv.Itoa(proxy.AppMCPMaxArgsBytes)) {
		t.Fatalf("status %d %.200s, want 400 naming the limit", rec.Code, rec.Body)
	}
	if len(r.worker.seen()) != 0 {
		t.Error("a refused call reached the function")
	}
}

// A nested or bulk body wraps the arguments, so it has room above the arguments' limit.
func TestAWriteBodyHasRoomForArgumentsAtTheLimit(t *testing.T) {
	wrapped := `{"r":"` + strings.Repeat("a", proxy.AppMCPMaxArgsBytes) + `"}`
	if _, ref := readAppBody(bodyRequest(wrapped)); ref != nil {
		t.Errorf("arguments at the limit inside their envelope were refused: %+v", ref)
	}
	_, ref := readAppBody(bodyRequest(strings.Repeat("a", maxAppBody+1)))
	if ref == nil || !strings.Contains(ref.message, strconv.Itoa(maxAppBody)) {
		t.Errorf("an oversized body answered %+v, want the limit named", ref)
	}
}

// bodyRequest is a write carrying body.
func bodyRequest(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
}
