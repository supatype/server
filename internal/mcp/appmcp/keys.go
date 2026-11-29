package appmcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/supatype/server/internal/mcp/mcpserver"
)

// keyPrefix starts every per-user API key (contract section 3).
const keyPrefix = "stmcp_"

// keyShape is what a key looks like: the prefix and 40 base62 characters. Anything else is refused
// before the gateway is asked.
var keyShape = regexp.MustCompile(`^stmcp_[0-9A-Za-z]{40}$`)

// Bounds on the exchange cache. An agent session makes several requests, and each would otherwise
// be an exchange. The cache lives well inside the exchanged token's own 300s, so a revoked key
// still stops working within the contract's window.
const (
	exchangeTTL   = 30 * time.Second
	exchangeLimit = 1024
)

// isAPIKey reports whether a bearer value is meant as an API key, whatever else is wrong with it.
func isAPIKey(bearer string) bool { return strings.HasPrefix(bearer, keyPrefix) }

type exchangeKey struct {
	tenant  mcpserver.Tenant
	gateway string
	key     [sha256.Size]byte
	headers [sha256.Size]byte
}

// keyExchanger trades a per-user API key for a short-lived token at the gateway, so the raw key
// never goes anywhere else: not to PostgREST and not into a log.
type keyExchanger struct {
	up    mcpserver.Upstream
	cache *mcpserver.TTLCache[exchangeKey, string]
}

func newKeyExchanger(up mcpserver.Upstream, clock func() time.Time) *keyExchanger {
	return &keyExchanger{up: up, cache: mcpserver.NewTTLCache[exchangeKey, string](exchangeLimit, clock)}
}

// exchange returns the access token for the key, from the cache or the gateway. A key the gateway
// does not know or has revoked is mcpserver.ErrTokenRefused, and is never cached.
func (k *keyExchanger) exchange(ctx context.Context, id mcpserver.Identity, key string) (string, error) {
	if !keyShape.MatchString(key) {
		return "", mcpserver.ErrTokenRefused
	}
	ck := exchangeKey{tenant: id.Tenant, gateway: id.Gateway, key: sha256.Sum256([]byte(key)), headers: id.HeadersHash()}
	if tok, ok := k.cache.Get(ck); ok {
		return tok, nil
	}
	tok, ttl, err := k.ask(ctx, id, key)
	if err != nil {
		return "", err
	}
	k.cache.Put(ck, tok, k.cache.Now().Add(min(ttl, exchangeTTL)))
	return tok, nil
}

type exchangeAnswer struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

// ask makes the exchange call. It names the app resource the token is for, so a custom domain gets
// its own audience, and carries no bearer, so the proof is made over an empty token.
func (k *keyExchanger) ask(ctx context.Context, id mcpserver.Identity, key string) (string, time.Duration, error) {
	body, _ := json.Marshal(map[string]string{"key": key, "resource": appResource(id.Project)})
	resp, err := k.up.Do(ctx, mcpserver.UpstreamRequest{
		Gateway: id.Gateway, TenantHeaders: id.TenantHeaders, Method: http.MethodPost, Path: keyPath, Body: body, ProveWithoutToken: true,
	})
	if err := gatewayFailure(err, key); err != nil {
		return "", 0, err
	}
	switch resp.Status {
	case http.StatusOK:
		return readExchange(resp.Body)
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", 0, mcpserver.ErrTokenRefused
	}
	return "", 0, fmt.Errorf("%w: the key exchange answered %d", mcpserver.ErrGatewayUnavailable, resp.Status)
}

func readExchange(body []byte) (string, time.Duration, error) {
	var a exchangeAnswer
	if err := json.Unmarshal(body, &a); err != nil || a.AccessToken == "" {
		return "", 0, fmt.Errorf("%w: unreadable key exchange", mcpserver.ErrGatewayUnavailable)
	}
	return a.AccessToken, time.Duration(a.ExpiresIn) * time.Second, nil
}
