package conf

import (
	"net"
	"testing"
)

func TestValidateHTTPHookHost(t *testing.T) {
	original := lookupIP
	t.Cleanup(func() { lookupIP = original })

	if err := validateHTTPHookHost(""); err == nil {
		t.Fatal("expected an error for an empty host")
	}
	if err := validateHTTPHookHost("localhost."); err == nil {
		t.Fatal("expected an error for localhost")
	}
	if err := validateHTTPHookHost("1.1.1.1"); err != nil {
		t.Fatalf("public IP literal rejected: %v", err)
	}
	if err := validateHTTPHookHost("10.0.0.1"); err == nil {
		t.Fatal("expected an error for a private IP literal")
	}

	lookupIP = func(string) ([]net.IP, error) {
		return nil, &net.DNSError{IsNotFound: true}
	}
	if err := validateHTTPHookHost("hooks.invalid"); err != nil {
		t.Fatalf("unresolvable host rejected at save time: %v", err)
	}

	lookupIP = func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	if err := validateHTTPHookHost("hooks.example.com"); err != nil {
		t.Fatalf("public-resolving host rejected: %v", err)
	}

	lookupIP = func(string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("10.0.0.7")}, nil
	}
	if err := validateHTTPHookHost("internal.example.com"); err == nil {
		t.Fatal("expected an error for a host resolving to a private address")
	}

	lookupIP = func(string) ([]net.IP, error) {
		return []net.IP{{1, 2, 3}}, nil
	}
	if err := validateHTTPHookHost("malformed.example.com"); err == nil {
		t.Fatal("expected an error for a malformed resolved address")
	}
}
