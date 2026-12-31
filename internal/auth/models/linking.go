package models

import (
	"slices"
	"strings"

	"github.com/gofrs/uuid"
	"github.com/supatype/server/internal/auth/provider"
	"github.com/supatype/server/internal/auth/storage"
	"github.com/supatype/server/internal/conf"
)

// GetAccountLinkingDomain returns a string that describes the account linking
// domain. An account linking domain describes a set of Identity entities that
// _should_ generally fall under the same User entity. It's just a runtime
// string, and is not typically persisted in the database. This value can vary
// across time.
func GetAccountLinkingDomain(provider string, ownLinkingDomains []string) string {
	if strings.HasPrefix(provider, "sso:") || slices.Contains(ownLinkingDomains, provider) {
		// when the provider ID is a SSO provider, then the linking
		// domain is the provider itself i.e. there can only be one
		// user + identity per identity provider
		return provider
	}

	// otherwise, the linking domain is the default linking domain that
	// links all accounts
	return "default"
}

type AccountLinkingDecision = int

const (
	AccountExists AccountLinkingDecision = iota
	CreateAccount
	LinkAccount
	MultipleAccounts
	// ExistingAccountOnUnverifiedDomain is a first SSO login whose email
	// already has an account, on a domain the provider has not verified. It
	// is refused: linking needs a verified domain, and creating a second
	// account for the same address is what verification exists to avoid.
	ExistingAccountOnUnverifiedDomain
)

type AccountLinkingResult struct {
	Decision       AccountLinkingDecision
	User           *User
	Identities     []*Identity
	LinkingDomain  string
	CandidateEmail provider.Email
}

// determineSSOAccountLinking decides the first login through an SSO provider
// whose email is ssoEmail, as the provider sent it. The candidate is the
// regular account (is_sso_user false) with that email exactly, or else the
// only one with it in another case. It is linked when onVerifiedDomain says
// the email is on a verified domain of the provider, and the login is refused
// otherwise. With no such account a new SSO account is created, as for any
// SSO login; with several and none exact the decision is MultipleAccounts. The
// linked account stays a regular account, so it keeps its email and every way
// it already signs in.
func determineSSOAccountLinking(tx *storage.Connection, aud, ssoEmail string, candidateEmail provider.Email, linkingDomain string, onVerifiedDomain bool) (AccountLinkingResult, error) {
	result := AccountLinkingResult{Decision: CreateAccount, LinkingDomain: linkingDomain, CandidateEmail: candidateEmail}

	// The unique index on email where is_sso_user is false is
	// case-sensitive, so at most one regular account has ssoEmail exactly.
	// Without it, two rows are enough to tell one account from several.
	const regular = "instance_id = ? and aud = ? and is_sso_user = false"
	var existing []*User
	if err := tx.Q().Where(regular+" and email = ?", uuid.Nil, aud, ssoEmail).All(&existing); err != nil {
		return AccountLinkingResult{}, err
	}
	if len(existing) == 0 {
		if err := tx.Q().Where(regular+" and lower(email) = ?", uuid.Nil, aud, strings.ToLower(ssoEmail)).Limit(2).All(&existing); err != nil {
			return AccountLinkingResult{}, err
		}
	}

	switch {
	case len(existing) == 0:
	case len(existing) > 1:
		result.Decision = MultipleAccounts
	case onVerifiedDomain:
		result.Decision = LinkAccount
		result.User = existing[0]
	default:
		result.Decision = ExistingAccountOnUnverifiedDomain
	}
	return result, nil
}

// hasVerifiedEmail reports whether the provider verified an email equal to email, ignoring case.
func hasVerifiedEmail(emails []provider.Email, email string) bool {
	return slices.ContainsFunc(emails, func(e provider.Email) bool {
		return e.Verified && strings.EqualFold(e.Email, email)
	})
}

// hasUnverifiedMicrosoftEmail reports whether identity came from Microsoft with an email Microsoft did
// not vouch for. A refused login leaves such an identity behind, and it says nothing about who owns the
// address.
func hasUnverifiedMicrosoftEmail(identity *Identity) bool {
	issuer, _ := identity.IdentityData["iss"].(string)
	verified, _ := identity.IdentityData["email_verified"].(bool)
	return provider.IsMicrosoftIssuer(issuer) && !verified
}

// DetermineAccountLinking uses the provided data and database state to compute a decision on whether:
// - A new User should be created (CreateAccount)
// - A new Identity should be created (LinkAccount) with a UserID pointing to an existing user account
// - Nothing should be done (AccountExists)
// - It's not possible to decide due to data inconsistency (MultipleAccounts) and the caller should decide
//
// ssoDomainVerified is the caller's answer for an SSO provider: whether the
// primary email is on a verified domain of that provider. Other providers
// pass false.
//
// Errors signal failure in processing only, like database access errors.
func DetermineAccountLinking(tx *storage.Connection, config *conf.GlobalConfiguration, emails []provider.Email, aud, providerName, sub string, ssoDomainVerified bool) (AccountLinkingResult, error) {
	var verifiedEmails []string
	var candidateEmail provider.Email
	// primaryEmail is the primary email as the provider sent it, before
	// candidateEmail lowercases it.
	var primaryEmail string
	for _, email := range emails {
		if email.IsTrusted(config.Mailer.Autoconfirm) {
			verifiedEmails = append(verifiedEmails, strings.ToLower(email.Email))
		}
		if email.Primary {
			candidateEmail = email
			candidateEmail.Email = strings.ToLower(email.Email)
			primaryEmail = email.Email
		}
	}

	// this is the linking domain for the new identity
	candidateLinkingDomain := GetAccountLinkingDomain(providerName, config.Experimental.ProvidersWithOwnLinkingDomain)

	if identity, terr := FindIdentityByIdAndProvider(tx, sub, providerName); terr == nil {
		// account exists

		var user *User
		if user, terr = FindUserByID(tx, identity.UserID); terr != nil {
			return AccountLinkingResult{}, terr
		}

		// we overwrite the email with the existing user's email since the user
		// could have an empty email. Only a provider-verified email equal to the
		// stored one can keep it verified.
		candidateEmail.Email = user.GetEmail()
		candidateEmail.Verified = hasVerifiedEmail(emails, candidateEmail.Email)
		return AccountLinkingResult{
			Decision:       AccountExists,
			User:           user,
			Identities:     []*Identity{identity},
			LinkingDomain:  candidateLinkingDomain,
			CandidateEmail: candidateEmail,
		}, nil
	} else if !IsNotFoundError(terr) {
		return AccountLinkingResult{}, terr
	}

	// the identity does not exist, so we need to check if we should create a new account
	// or link to an existing one
	if strings.HasPrefix(providerName, "sso:") && slices.Contains(verifiedEmails, candidateEmail.Email) {
		return determineSSOAccountLinking(tx, aud, primaryEmail, candidateEmail, candidateLinkingDomain, ssoDomainVerified)
	}

	if len(verifiedEmails) == 0 {
		// if there are no verified emails, we always decide to create a new account
		user, terr := IsDuplicatedEmail(tx, candidateEmail.Email, aud, nil, config.Experimental.ProvidersWithOwnLinkingDomain)
		if terr != nil {
			return AccountLinkingResult{}, terr
		}
		if user != nil {
			candidateEmail.Email = ""
		}
		return AccountLinkingResult{
			Decision:       CreateAccount,
			LinkingDomain:  candidateLinkingDomain,
			CandidateEmail: candidateEmail,
		}, nil
	}

	var similarIdentities []*Identity
	var similarUsers []*User

	// look for similar identities and users based on email
	if terr := tx.Q().Eager().Where("email = any (?)", verifiedEmails).All(&similarIdentities); terr != nil {
		return AccountLinkingResult{}, terr
	}

	if candidateLinkingDomain == "default" {
		// there can be multiple user accounts with the same email when is_sso_user is true
		// so we just do not consider those similar user accounts
		if terr := tx.Q().Eager().Where("email = any (?) and is_sso_user = false", verifiedEmails).All(&similarUsers); terr != nil {
			return AccountLinkingResult{}, terr
		}
	}

	// Need to check if the new identity should be assigned to an
	// existing user or to create a new user, according to the automatic
	// linking rules
	var linkingIdentities []*Identity

	// now let's see if there are any existing and similar identities in
	// the same linking domain
	for _, identity := range similarIdentities {
		if hasUnverifiedMicrosoftEmail(identity) {
			continue
		}
		if GetAccountLinkingDomain(identity.Provider, config.Experimental.ProvidersWithOwnLinkingDomain) == candidateLinkingDomain {
			linkingIdentities = append(linkingIdentities, identity)
		}
	}

	if len(linkingIdentities) == 0 {
		if len(similarUsers) == 1 {
			// no similarIdentities but a user with the same email exists
			// so we link this new identity to the user
			// TODO: Backfill the missing identity for the user
			return AccountLinkingResult{
				Decision:       LinkAccount,
				User:           similarUsers[0],
				Identities:     linkingIdentities,
				LinkingDomain:  candidateLinkingDomain,
				CandidateEmail: candidateEmail,
			}, nil
		} else if len(similarUsers) > 1 {
			// this shouldn't happen since there is a partial unique index on (email and is_sso_user = false)
			return AccountLinkingResult{
				Decision:       MultipleAccounts,
				Identities:     linkingIdentities,
				LinkingDomain:  candidateLinkingDomain,
				CandidateEmail: candidateEmail,
			}, nil
		} else {
			// there are no identities in the linking domain, we have to
			// create a new identity and new user
			return AccountLinkingResult{
				Decision:       CreateAccount,
				LinkingDomain:  candidateLinkingDomain,
				CandidateEmail: candidateEmail,
			}, nil
		}
	}

	// there is at least one identity in the linking domain let's do a
	// sanity check to see if all of the identities in the domain share the
	// same user ID
	linkingUserId := linkingIdentities[0].UserID
	for _, identity := range linkingIdentities {
		if identity.UserID != linkingUserId {
			// ok this linking domain has more than one user account
			// caller should decide what to do

			return AccountLinkingResult{
				Decision:       MultipleAccounts,
				Identities:     linkingIdentities,
				LinkingDomain:  candidateLinkingDomain,
				CandidateEmail: candidateEmail,
			}, nil
		}
	}

	// there's only one user ID in this linking domain, we can go on and
	// create a new identity and link it to the existing account

	var user *User
	var terr error

	if user, terr = FindUserByID(tx, linkingUserId); terr != nil {
		return AccountLinkingResult{}, terr
	}

	return AccountLinkingResult{
		Decision:       LinkAccount,
		User:           user,
		Identities:     linkingIdentities,
		LinkingDomain:  candidateLinkingDomain,
		CandidateEmail: candidateEmail,
	}, nil
}
