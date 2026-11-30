package gateway

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/supatype/server/internal/auth/oauthserver"
)

// consentConfigPath is what the default consent page asks, on its own origin, for what it cannot
// know from its address: the app's name. The page is a static bundle with nothing built into it,
// and the manifest is the gateway's, so the gateway answers this itself, ahead of the auth service
// mounted under /auth/v1.
//
// It carries no secret, and no key the page must hold: when the project has captcha on it names the
// provider and the public site key, which the widget in the browser needs and settings publishes.
// It carries no apikey. The auth routes the page calls (settings, authorize, token, otp and the
// consent routes) read no apikey and sit behind no key check in either deployment's Kong, so there
// is nothing to inject.
const consentConfigPath = "/auth/v1/oauth/consent/config"

// consentConfig is the document the page reads.
type consentConfig struct {
	App consentConfigApp `json:"app"`
	// Captcha is present only when the project has captcha on and a site key to render it with.
	Captcha *oauthserver.ConsentCaptcha `json:"captcha,omitempty"`
}

type consentConfigApp struct {
	Name string `json:"name"`
}

// buildConsentConfig answers with the app MCP's `mcp.app.name` from the manifest, and the host the
// request came to when the app has none (or the app MCP is off): what a visitor can recognise.
func buildConsentConfig(d *Deps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.Host
		if app, on := d.appMCP().app(r); on {
			if named := strings.TrimSpace(app.Name); named != "" {
				name = named
			}
		}
		body, err := json.Marshal(consentConfig{App: consentConfigApp{Name: name}, Captcha: consentCaptcha(d)})
		if err != nil {
			http.Error(w, "could not encode the consent configuration", http.StatusInternalServerError)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "application/json; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(body)
	})
}

func consentCaptcha(d *Deps) *oauthserver.ConsentCaptcha {
	if d.ConsentCaptcha == nil {
		return nil
	}
	return oauthserver.ConsentCaptchaFor(d.ConsentCaptcha())
}
