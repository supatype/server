package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/supatype/server/internal/auth/models"
	"github.com/supatype/server/internal/utilities"
)

func TestSAMLMetadataURLRejectsNonPublicHosts(t *testing.T) {
	urls := []string{
		"https://localhost/metadata",
		"https://127.0.0.1/metadata",
		"https://10.0.0.1/metadata",
		"https://172.16.0.1/metadata",
		"https://192.168.1.1/metadata",
		"https://169.254.169.254/latest/meta-data",
		"https://100.64.0.1/metadata",
		"https://198.18.0.1/metadata",
		"https://[::1]/metadata",
		"https://[::ffff:127.0.0.1]/metadata",
	}
	for _, metadataURL := range urls {
		t.Run(metadataURL, func(t *testing.T) {
			params := &CreateSSOProviderParams{Type: "saml", MetadataURL: metadataURL}
			if err := params.validate(false, samlDevPolicy{}); err == nil {
				t.Fatalf("validate accepted non-public metadata_url %q", metadataURL)
			}
		})
	}
}

func TestSAMLMetadataFetchRefusesLoopbackRedirect(t *testing.T) {
	internalHit := false
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHit = true
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte("<internal-secret/>"))
	}))
	defer internal.Close()

	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/metadata", http.StatusFound)
	}))
	defer front.Close()

	old := http.DefaultClient
	http.DefaultClient = front.Client()
	defer func() { http.DefaultClient = old }()

	params := &CreateSSOProviderParams{Type: "saml", MetadataURL: front.URL}
	if _, _, err := params.metadata(context.Background(), samlDevPolicy{}); err == nil {
		t.Fatal("expected metadata fetch to fail")
	}
	if internalHit {
		t.Fatal("metadata fetch followed redirect to the internal server")
	}
}

func TestSAMLMetadataFetchRefusesRedirectHopWhenFrontReachable(t *testing.T) {
	internalHit := false
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHit = true
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte("<internal-secret/>"))
	}))
	defer internal.Close()

	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/metadata", http.StatusFound)
	}))
	defer front.Close()

	oldTransport := newSAMLMetadataTransport
	newSAMLMetadataTransport = func(bool) http.RoundTripper {
		return front.Client().Transport
	}
	defer func() { newSAMLMetadataTransport = oldTransport }()

	if _, err := fetchSAMLMetadata(context.Background(), front.URL, false); err == nil {
		t.Fatal("metadata fetch followed a redirect without error")
	}
	if internalHit {
		t.Fatal("redirect hop was followed to the internal server")
	}
}

func TestCustomOAuthURLValidationRejectsNonPublicHosts(t *testing.T) {
	urls := []string{
		"https://localhost/token",
		"https://127.0.0.1/token",
		"https://10.0.0.1/token",
		"https://169.254.169.254/token",
		"https://100.64.0.1/token",
		"https://198.18.0.1/token",
		"https://192.0.2.1/token",
		"https://[::1]/token",
		"https://[::ffff:127.0.0.1]/token",
	}
	for _, rawURL := range urls {
		t.Run(rawURL, func(t *testing.T) {
			params := &AdminCustomOAuthProviderParams{
				ProviderType:     "oauth2",
				AuthorizationURL: "https://example.com/authorize",
				TokenURL:         rawURL,
				UserinfoURL:      "https://example.com/userinfo",
			}
			if err := validateProviderURLs(params, models.ProviderTypeOAuth2); err == nil {
				t.Fatalf("validateProviderURLs accepted non-public URL %q", rawURL)
			}
			if err := utilities.ValidateOAuthURL(rawURL); err == nil {
				t.Fatalf("ValidateOAuthURL accepted non-public URL %q", rawURL)
			}
		})
	}
}
