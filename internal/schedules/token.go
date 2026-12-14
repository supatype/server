package schedules

import (
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
)

// Issuer is the `iss` of the internal token a timed job's call carries, so a function can tell it from
// a user's token.
const Issuer = "supatype:schedules"

// JobClaim names the job an internal token was minted for. It is in the reserved `supatype_` namespace,
// so the data plane refuses a request that carries it from outside: the token proves a call came from
// this server's clock to a function, and cannot be replayed against the API.
const JobClaim = "supatype_schedule"

// slack is how long a token outlives its call's timeout, for a function that checks it late.
const slack = 30 * time.Second

// MintToken is the internal token a timed job's call carries: HS256, signed with the project's JWT
// secret as the server signs its other internal tokens (studioauth.MintAppMCPToolToken), with the
// job's name, and valid for the call's timeout and a little more. It carries no role and no user, so it
// grants nothing to the data API. It rides as the call's bearer, where an internal call to /functions/v1
// carries its token. It is "" when there is no secret to sign with.
func MintToken(secret, job string, now time.Time, timeout time.Duration) (string, error) {
	if secret == "" {
		return "", nil
	}
	claims := jwt.MapClaims{
		"iss":    Issuer,
		"sub":    "schedule:" + job,
		JobClaim: job,
		"iat":    now.Unix(),
		"exp":    now.Add(timeout + slack).Unix(),
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
}
