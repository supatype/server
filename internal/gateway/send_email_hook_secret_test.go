package gateway

import (
	"encoding/base64"
	"strings"
	"testing"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
	"github.com/stretchr/testify/require"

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

// The configuration checks a secret's characters, not that it decodes. One that
// does not decode verifies nothing, and must not stop the next one being tried.
func TestASecretThatDoesNotDecodeIsPassedOver(t *testing.T) {
	payload := []byte(`{}`)
	broken := "v1,whsec_" + strings.Repeat("A", 33)
	require.True(t, conf.IsSymmetricHookSecret(broken))

	good := "whsec_" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	headers := signedRequest(t, good, payload).Header

	require.Error(t, verifySendEmailHookSignature(payload, headers, conf.HTTPHookSecrets{broken}))
	require.NoError(t, verifySendEmailHookSignature(payload, headers, conf.HTTPHookSecrets{broken, "v1," + good}))
}
