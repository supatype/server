// Package trustedtoken checks tokens from outside issuers a project has chosen to trust. It holds
// no database access: it takes a token and the entries it was built with and answers with the identity and
// claims the token proves, or a refusal that says why.
package trustedtoken

import "fmt"

// Reason says why a token was refused. It goes in logs, never in a response, so a caller learns
// nothing about which check failed.
type Reason string

const (
	ReasonMalformed   Reason = "malformed"
	ReasonNoIssuer    Reason = "no_matching_issuer"
	ReasonAlgorithm   Reason = "algorithm_not_allowed"
	ReasonSignature   Reason = "bad_signature"
	ReasonKey         Reason = "no_usable_key"
	ReasonAudience    Reason = "wrong_audience"
	ReasonIssuer      Reason = "issuer_mismatch"
	ReasonExpired     Reason = "expired"
	ReasonNotYetValid Reason = "not_yet_valid"
	ReasonLifetime    Reason = "lifetime_too_long"
	ReasonSubject     Reason = "subject_missing"
	ReasonTenant      Reason = "tenant_missing"
	ReasonClaim       Reason = "claim_missing"
	ReasonEntry       Reason = "entry_not_usable"
	ReasonTenantMoved Reason = "tenant_changed"
)

// Refusal is the error Verify returns for a token it will not accept.
type Refusal struct {
	Reason      Reason
	Integration string
	Err         error
}

func (r *Refusal) Error() string {
	if r.Err == nil {
		return fmt.Sprintf("token refused: %s", r.Reason)
	}
	return fmt.Sprintf("token refused: %s: %v", r.Reason, r.Err)
}

func (r *Refusal) Unwrap() error { return r.Err }

func refuse(reason Reason, err error) *Refusal {
	return &Refusal{Reason: reason, Err: err}
}
