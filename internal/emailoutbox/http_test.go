package emailoutbox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/supatype/server/internal/emaildesigns"
)

func (r *rig) call(method, path string, into any) int {
	r.t.Helper()
	rec := httptest.NewRecorder()
	r.svc.Handler().ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	if into != nil {
		require.NoError(r.t, json.Unmarshal(rec.Body.Bytes(), into), rec.Body.String())
	}
	return rec.Code
}

func TestTheHistoryIsReadAPageAtATime(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	r.create("orders", ada)
	r.create("bookings", ada)
	r.step()
	var page struct{ Deliveries []Email }
	require.Equal(t, http.StatusOK, r.call("GET", "/?limit=2", &page))
	require.Len(t, page.Deliveries, 2)
	assert.Equal(t, int64(3), page.Deliveries[0].Seq)
	require.Equal(t, http.StatusOK, r.call("GET", "/?limit=2&before=2", &page))
	assert.Len(t, page.Deliveries, 1)
	require.Equal(t, http.StatusOK, r.call("GET", "/?email=newOrder&status=sent", &page))
	assert.Len(t, page.Deliveries, 1)
	require.Equal(t, http.StatusOK, r.call("GET", "/?status=held", &page))
	assert.Empty(t, page.Deliveries)
}

func TestOneEmailIsReadWithWhatItSaidAndSentAgain(t *testing.T) {
	r := newRig(t)
	r.create("bookings", ada)
	id := r.only().ID
	assert.Equal(t, http.StatusConflict, r.call("POST", "/"+id+"/send", nil))
	r.step()
	var one struct{ Delivery Detail }
	require.Equal(t, http.StatusOK, r.call("GET", "/"+id, &one))
	assert.Contains(t, *one.Delivery.HTML, "Total 12.50")
	assert.Equal(t, "id-1", *one.Delivery.ProviderID)
	assert.Len(t, one.Delivery.AttemptLog, 1)
	require.Equal(t, http.StatusOK, r.call("POST", "/"+id+"/send", &one))
	assert.Equal(t, StatusPending, one.Delivery.Status)
}

func TestTheAdminAPISaysWhatIsWrong(t *testing.T) {
	r := newRig(t)
	const unknown = "/5f2c1a52-7a0c-4a5e-9d53-0a4f0c9b7a11"
	assert.Equal(t, http.StatusNotFound, r.call("GET", unknown, nil))
	assert.Equal(t, http.StatusNotFound, r.call("POST", unknown+"/send", nil))
	assert.Equal(t, http.StatusNotFound, r.call("GET", "/nonsense", nil))
	var hour struct{ Hour Hour }
	require.Equal(t, http.StatusOK, r.call("GET", "/hour", &hour))
	assert.Equal(t, Hour{Limit: 100}, hour.Hour)
	r.designs.off = emaildesigns.ErrOff
	for _, call := range [][2]string{{"GET", "/"}, {"GET", "/hour"}, {"GET", unknown}, {"POST", unknown + "/send"}} {
		assert.Equal(t, http.StatusServiceUnavailable, r.call(call[0], call[1], nil))
	}
	r.designs.off = nil
	_, err := r.pool.Exec(context.Background(), "drop table email.delivery_attempts, email.deliveries")
	require.NoError(t, err)
	var body struct{ Error string }
	for _, call := range [][2]string{{"GET", "/"}, {"GET", "/hour"}, {"GET", unknown}, {"POST", unknown + "/send"}} {
		assert.Equal(t, http.StatusInternalServerError, r.call(call[0], call[1], &body))
		assert.Equal(t, "could not read or change the sent emails", body.Error)
	}
}
