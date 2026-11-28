package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func testIdentity() Identity {
	return Identity{Project: projectOf(testTenant), Sub: "u1", ClientID: "client-1", Token: testToken, TenantHeaders: kongHeaders(testTenant)}
}

const adminAnswer = `{"allowed":true,"role":"admin","sub":"u1","permissions":{"read":true,"write":true,"elevatedSql":true}}`

func TestGatewayVerifierAsksTheProjectsGateway(t *testing.T) {
	up := (&fakeUpstream{}).reply(http.StatusOK, adminAnswer)
	c, err := GatewayVerifier{Upstream: up}.Verify(context.Background(), testIdentity())
	if err != nil {
		t.Fatal(err)
	}
	if c.Role != "admin" || !c.Perms.Write || !c.Perms.ElevatedSQL || c.Perms.SQLEditor || c.Tenant != testTenant || c.ClientID != "client-1" {
		t.Fatalf("caller = %+v: role and capability set must be the gateway's answer, as given", c)
	}
	got := up.only(t)
	if got.Method != http.MethodGet || got.Path != "/studio/auth/verify" || got.Gateway != projectOf(testTenant).Gateway {
		t.Errorf("request = %s %s%s", got.Method, got.Gateway, got.Path)
	}
	if got.Token != testToken || got.ActingMode != "" || got.TenantHeaders.Get("X-Supatype-Tenant-Sig") != kongSig(testTenant) {
		t.Errorf("token %q mode %q headers %v", got.Token, got.ActingMode, got.TenantHeaders)
	}
}

func TestGatewayVerifierRefusals(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"gateway 401", http.StatusUnauthorized, `{"allowed":false}`, ErrTokenRefused},
		{"gateway 403", http.StatusForbidden, `{"allowed":false}`, ErrNotMember},
		{"gateway 500", http.StatusInternalServerError, ``, ErrGatewayUnavailable},
		{"gateway 404", http.StatusNotFound, ``, ErrGatewayUnavailable},
		{"redirect", http.StatusFound, ``, ErrGatewayUnavailable},
		{"not json", http.StatusOK, `<html>`, ErrGatewayUnavailable},
		{"allowed false", http.StatusOK, `{"allowed":false,"role":"admin","sub":"u1","permissions":{}}`, ErrGatewayUnavailable},
		{"no permissions", http.StatusOK, `{"allowed":true,"role":"admin","sub":"u1"}`, ErrGatewayUnavailable},
		{"no role", http.StatusOK, `{"allowed":true,"role":"","sub":"u1","permissions":{}}`, ErrGatewayUnavailable},
		{"other subject", http.StatusOK, `{"allowed":true,"role":"admin","sub":"u2","permissions":{"read":true}}`, ErrTokenRefused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := (&fakeUpstream{}).reply(tc.status, tc.body)
			if _, err := (GatewayVerifier{Upstream: up}).Verify(context.Background(), testIdentity()); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

type failingUpstream struct{ err error }

func (f failingUpstream) Do(context.Context, UpstreamRequest) (UpstreamResponse, error) {
	return UpstreamResponse{}, f.err
}

func TestGatewayVerifierUnreachableFailsClosedWithoutTheToken(t *testing.T) {
	up := failingUpstream{err: errors.New("dial failed for " + testToken)}
	_, err := GatewayVerifier{Upstream: up}.Verify(context.Background(), testIdentity())
	if !errors.Is(err, ErrGatewayUnavailable) {
		t.Fatalf("err = %v, want ErrGatewayUnavailable", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatalf("err %q names the token", err)
	}
}
