package gateway

import (
	"testing"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"

	"github.com/supatype/server/internal/conf"
)

// A secret that holds no key signs for anybody, and one in another shape is not
// one the configuration would have accepted for an HTTP hook.
func TestTheSendEmailHookRefusesUnusableSecrets(t *testing.T) {
	payload := []byte(`{}`)
	for name, secret := range map[string]string{
		"no key":           "whsec_",
		"only line ends":   "whsec_\r\n",
		"a very short key": "whsec_YQ==",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := standardwebhooks.NewWebhook(secret); err != nil {
				t.Skipf("the library refuses it already: %v", err)
			}
			headers := signedRequest(t, secret, payload).Header
			if err := verifySendEmailHookSignature(payload, headers, conf.HTTPHookSecrets{"v1," + secret}); err == nil {
				t.Error("verified")
			}
		})
	}
}
