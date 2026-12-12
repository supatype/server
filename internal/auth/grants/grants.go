// Package grants holds the grant_type names that more than one package must agree on.
//
// It imports nothing, so both the auth handler and the platform sign-in tally can use it without a
// cycle. A name added here is seen by both, so the two cannot drift apart.
package grants

// TokenExchange is the short name of the token exchange grant.
const TokenExchange = "token_exchange"

// TokenExchangeURN is the RFC 8693 name of the same grant.
const TokenExchangeURN = "urn:ietf:params:oauth:grant-type:token-exchange"

// IsTokenExchange reports whether a grant_type names the token exchange grant, by either name.
func IsTokenExchange(grant string) bool {
	return grant == TokenExchange || grant == TokenExchangeURN
}
