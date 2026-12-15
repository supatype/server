package utilities

import (
	"net/http"
	"net/http/httptest"
	tst "testing"

	"github.com/stretchr/testify/require"
)

func TestWriteJSONNoStore(t *tst.T) {
	rec := httptest.NewRecorder()
	WriteJSONNoStore(rec, http.StatusAccepted, map[string]bool{"ok": true})
	require.Equal(t, http.StatusAccepted, rec.Code)
	require.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	require.JSONEq(t, `{"ok":true}`, rec.Body.String())
}

func TestWriteCodeMessage(t *tst.T) {
	rec := httptest.NewRecorder()
	WriteCodeMessage(rec, http.StatusConflict, "needs_reauth", "the owner must connect again")
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	require.JSONEq(t, `{"code":"needs_reauth","message":"the owner must connect again"}`, rec.Body.String())
}
