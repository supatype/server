package oauthserver

import (
	"strings"

	"github.com/supatype/server/internal/conf"
)

// ConsentCaptcha is the widget the consent page renders: the provider and its public site key. It
// never carries the provider secret.
type ConsentCaptcha struct {
	Provider string `json:"provider"`
	SiteKey  string `json:"site_key"`
}

// consentCaptchaOrigins are the origins a provider's widget needs, and nothing else. Turnstile
// documents one origin for its script and frame; hCaptcha documents its domain and subdomains for
// script, frame, style and connect.
var consentCaptchaOrigins = map[string]struct{ script, frame, style, connect string }{
	"turnstile": {script: "https://challenges.cloudflare.com", frame: "https://challenges.cloudflare.com"},
	"hcaptcha": {
		script:  "https://hcaptcha.com https://*.hcaptcha.com",
		frame:   "https://hcaptcha.com https://*.hcaptcha.com",
		style:   "https://hcaptcha.com https://*.hcaptcha.com",
		connect: "https://hcaptcha.com https://*.hcaptcha.com",
	},
}

// ConsentCaptchaFor returns the widget the page should render, or nil when captcha is off, the
// provider is not one the page knows, or no site key is configured (a widget cannot render without
// it, so the page and its CSP stay as they are).
func ConsentCaptchaFor(c *conf.CaptchaConfiguration) *ConsentCaptcha {
	if c == nil || !c.Enabled || strings.TrimSpace(c.SiteKey) == "" {
		return nil
	}
	if _, known := consentCaptchaOrigins[c.Provider]; !known {
		return nil
	}
	return &ConsentCaptcha{Provider: c.Provider, SiteKey: strings.TrimSpace(c.SiteKey)}
}

// consentPageCSPFor is the page's CSP: the strict one, plus the chosen provider's origins when the
// project has captcha on.
func consentPageCSPFor(c *conf.CaptchaConfiguration) string {
	widget := ConsentCaptchaFor(c)
	if widget == nil {
		return consentPageCSP
	}
	o := consentCaptchaOrigins[widget.Provider]
	join := func(base, extra string) string {
		if extra == "" {
			return base
		}
		return base + " " + extra
	}
	csp := "default-src 'none'; script-src " + join("'self'", o.script) +
		"; style-src " + join("'self'", o.style) +
		"; img-src 'self' data:; font-src 'self'; connect-src " + join("'self'", o.connect) +
		"; frame-src " + o.frame +
		"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	return csp
}
