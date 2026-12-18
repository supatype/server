package gateway

import (
	"net/http"
	"strings"
	"testing"

	"github.com/supatype/server/internal/proxy"
	"github.com/supatype/server/internal/webhooks"
)

func webhooksRig(t *testing.T) *rig {
	t.Helper()
	svc := webhooks.New(webhooks.Deps{
		Manifest: func() *proxy.RouteManifest {
			return &proxy.RouteManifest{Webhooks: proxy.Webhooks{
				"posts": {
					"postEvents": {
						Model:  "Post",
						Events: []string{"create", "update"},
						URL:    proxy.WebhookURL{URL: "https://example.com/hooks/posts"},
						Secret: proxy.EnvRef{Env: "POST_WEBHOOK_SECRET"},
					},
				},
			}}
		},
	})
	return newRigWith(t, "dev", nil, []DepsOption{WithWebhooks(svc)})
}

func TestTheWebhooksAdminAPIIsUnderAdminV1ForTheServiceRoleOnly(t *testing.T) {
	r := webhooksRig(t)
	for _, call := range []struct{ method, target string }{
		{http.MethodGet, "/admin/v1/webhooks"},
		{http.MethodGet, "/admin/v1/webhooks/postEvents/deliveries"},
		{http.MethodPost, "/admin/v1/webhooks/postEvents/deliveries/00000000-0000-0000-0000-000000000000/resend"},
	} {
		if rec := r.do(call.method, call.target, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without the key: status = %d, want 401", call.method, call.target, rec.Code)
		}
	}
	rec := r.do(http.MethodGet, "/admin/v1/webhooks", asServiceRole)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"postEvents"`) {
		t.Fatalf("GET /admin/v1/webhooks: status = %d, body %s, want the webhook list", rec.Code, rec.Body.String())
	}
	if _, reached := r.lastHit(); reached {
		t.Error("a webhooks admin request reached an upstream; the service answers it itself")
	}
}
