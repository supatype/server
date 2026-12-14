package utilities

import (
	"encoding/json"
	"net/http"
)

// WriteJSON sends v as the response body with this status.
//
// Seven packages had grown their own copy of these three lines, three of them
// still spelling the parameter `interface{}`, and one of them logging an
// encode failure the other six discarded.
//
// The encode error is discarded here too, deliberately: it can only happen
// after the status line and headers are already on the wire, so there is
// nothing left to tell the caller and nothing for the server to do about it.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteJSONNoStore is WriteJSON for an answer that must never be cached or shared: it names the
// charset and sends Cache-Control: no-store.
func WriteJSONNoStore(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteCodeMessage replies in the {"code", "message"} error shape with Cache-Control: no-store.
func WriteCodeMessage(w http.ResponseWriter, status int, code, message string) {
	WriteJSONNoStore(w, status, map[string]string{"code": code, "message": message})
}
