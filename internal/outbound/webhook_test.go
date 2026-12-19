package outbound

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestSignedWebhookPostsStandardWebhookHeadersAndClassifiesRetry(t *testing.T) {
	var gotID, gotSig, gotEvent, gotBody, gotTimestamp string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotID = r.Header.Get("webhook-id")
		gotSig = r.Header.Get("webhook-signature")
		gotEvent = r.Header.Get("X-Supatype-Event")
		gotTimestamp = r.Header.Get("webhook-timestamp")
		gotBody = string(raw)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	now := time.Unix(1700000000, 0).UTC()
	key := []byte("signing-key")
	sender := &SignedWebhook{AllowPrivate: true, Now: func() time.Time { return now }, Client: srv.Client()}
	body := []byte(`{"event":"create"}`)
	res := sender.Send(context.Background(), Delivery{ID: "delivery-1", Event: "create", Body: body}, srv.URL, key)
	if res.Outcome != Retry || res.Status != http.StatusServiceUnavailable {
		t.Fatalf("result = %+v, want retry with 503", res)
	}
	if gotID != "delivery-1" || gotEvent != "create" || gotBody != string(body) {
		t.Errorf("delivery headers/body = id %q event %q body %q", gotID, gotEvent, gotBody)
	}
	if gotTimestamp != strconv.FormatInt(now.Unix(), 10) || gotSig != Sign(key, "delivery-1", now.Unix(), body) {
		t.Errorf("signature = %q timestamp = %q", gotSig, gotTimestamp)
	}
}

func TestSignedWebhookRefusesPlainHTTPUnlessPrivateIsAllowed(t *testing.T) {
	sender := &SignedWebhook{}
	res := sender.Send(context.Background(), Delivery{ID: "d", Body: []byte(`{}`)}, "http://example.com/hook", []byte("k"))
	if res.Outcome != Final || res.Reason == "" {
		t.Fatalf("result = %+v, want a final refusal", res)
	}
}
