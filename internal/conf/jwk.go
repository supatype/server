package conf

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/golang-jwt/jwt/v5"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/supatype/server/internal/jwtsecret"
)

type JwtKeysDecoder map[string]JwkInfo

type JwkInfo struct {
	PublicKey  jwk.Key `json:"public_key"`
	PrivateKey jwk.Key `json:"private_key"`
}

// Decode implements the Decoder interface
func (j *JwtKeysDecoder) Decode(value string) error {
	data := make([]json.RawMessage, 0)
	if err := json.Unmarshal([]byte(value), &data); err != nil {
		return err
	}

	config := JwtKeysDecoder{}
	for _, key := range data {
		if err := j.decodeKey(config, key); err != nil {
			return err
		}
	}

	*j = config
	return nil
}

func (j *JwtKeysDecoder) decodeKey(config JwtKeysDecoder, key []byte) error {
	privJwk, err := jwk.ParseKey(key)
	if err != nil {
		return err
	}
	return j.decodePrivateKey(config, privJwk)
}

func (j *JwtKeysDecoder) decodePrivateKey(
	config JwtKeysDecoder,
	privJwk jwk.Key,
) error {
	pubJwk, err := jwk.PublicKeyOf(privJwk)
	if err != nil {
		return err
	}
	return j.decodePublicKey(config, privJwk, pubJwk)
}

func (j *JwtKeysDecoder) decodePublicKey(
	config JwtKeysDecoder,
	privJwk jwk.Key,
	pubJwk jwk.Key,
) error {
	// all public keys should have the the use claim set to 'sig
	if err := pubJwk.Set(jwk.KeyUsageKey, "sig"); err != nil {
		return err
	}

	// all public keys should only have 'verify' set as the key_ops
	if err := pubJwk.Set(jwk.KeyOpsKey, jwk.KeyOperationList{jwk.KeyOpVerify}); err != nil {
		return err
	}

	config[pubJwk.KeyID()] = JwkInfo{
		PublicKey:  pubJwk,
		PrivateKey: privJwk,
	}
	return nil
}

func (j *JwtKeysDecoder) Validate() error {
	// Validate performs _minimal_ checks if the data stored in the key are valid.
	// By minimal, we mean that it does not check if the key is valid for use in
	// cryptographic operations. For example, it does not check if an RSA key's
	// `e` field is a valid exponent, or if the `n` field is a valid modulus.
	// Instead, it checks for things such as the _presence_ of some required fields,
	// or if certain keys' values are of particular length.
	//
	// Note that depending on the underlying key type, use of this method requires
	// that multiple fields in the key are properly populated. For example, an EC
	// key's "x", "y" fields cannot be validated unless the "crv" field is populated first.
	signingKeys := []jwk.Key{}
	for _, key := range *j {
		if err := key.PrivateKey.Validate(); err != nil {
			return err
		}
		// symmetric keys don't have public keys
		if key.PublicKey != nil {
			if err := key.PublicKey.Validate(); err != nil {
				return err
			}
		}

		if slices.Contains(key.PrivateKey.KeyOps(), jwk.KeyOpSign) {
			signingKeys = append(signingKeys, key.PrivateKey)
		}
	}

	switch {
	case len(signingKeys) == 0:
		return fmt.Errorf("no signing key detected")
	case len(signingKeys) > 1:
		return fmt.Errorf("multiple signing keys detected, only 1 signing key is supported")
	}

	return nil
}

func GetSigningJwk(config *JWTConfiguration) (jwk.Key, error) {
	for _, key := range config.Keys {
		// the private JWK with key_ops "sign" should be used as the signing key
		if slices.Contains(key.PrivateKey.KeyOps(), jwk.KeyOpSign) {
			return key.PrivateKey, nil
		}
	}
	return nil, fmt.Errorf("no signing key found")
}

func GetSigningKey(k jwk.Key) (any, error) {
	var key any
	if err := k.Raw(&key); err != nil {
		return nil, err
	}
	return key, nil
}

func GetSigningAlg(k jwk.Key) jwt.SigningMethod {
	if k == nil {
		return jwt.SigningMethodHS256
	}

	switch (k).Algorithm().String() {
	case "RS256":
		return jwt.SigningMethodRS256
	case "RS512":
		return jwt.SigningMethodRS512
	case "ES256":
		return jwt.SigningMethodES256
	case "ES512":
		return jwt.SigningMethodES512
	case "EdDSA":
		return jwt.SigningMethodEdDSA
	}

	// return HS256 to preserve existing behaviour
	return jwt.SigningMethodHS256
}

func FindPublicKeyByKid(kid string, config *JWTConfiguration) (any, error) {
	if k, ok := config.Keys[kid]; ok {
		key, err := GetSigningKey(k.PublicKey)
		if err != nil {
			return nil, err
		}
		return key, nil
	}
	if kid == config.KeyID {
		return []byte(config.Secret), nil
	}

	// don't return error, as a fallback key might be used
	return nil, nil
}

// KeyFunc is the key lookup every verifier of this deployment's access tokens
// uses: a token with a `kid` is checked against the configured key of that id,
// and an HS256 token with none (or with one that names no configured key) falls
// back to the shared secret. Anything else has no key, so it fails to verify.
func (c *JWTConfiguration) KeyFunc() jwt.Keyfunc {
	return func(token *jwt.Token) (interface{}, error) {
		if kid, ok := token.Header["kid"]; ok {
			if kidStr, ok := kid.(string); ok {
				key, err := FindPublicKeyByKid(kidStr, c)
				if err != nil {
					return nil, err
				}
				if key != nil {
					return key, nil
				}

				// otherwise try to use fallback
			}
		}
		if alg, ok := token.Header["alg"]; ok {
			if alg == jwt.SigningMethodHS256.Name {
				// preserve backward compatibility for cases where the kid is not set
				return []byte(c.Secret), nil
			}
		}

		return nil, fmt.Errorf("unrecognized JWT kid %v for algorithm %v", token.Header["kid"], token.Header["alg"])
	}
}

// SignsWithSharedSecret reports whether tokens are signed with a shared secret (HS256) rather than
// an asymmetric key pair. ID tokens can only be signed by a key pair, so the token service, the
// authorize check and the discovery document all ask this one question.
func SignsWithSharedSecret(config *JWTConfiguration) (bool, error) {
	signingJwk, err := GetSigningJwk(config)
	if err != nil {
		return false, err
	}
	return GetSigningAlg(signingJwk) == jwt.SigningMethodHS256, nil
}

// KeyFuncs is KeyFunc, then, while the rotation window of SecretPrevious is open, a lookup that
// verifies an HS256 token with the previous shared secret. A verifier tries them in order and accepts
// the first that verifies. Once the window closes only KeyFunc is returned.
func (c *JWTConfiguration) KeyFuncs() []jwt.Keyfunc {
	funcs := []jwt.Keyfunc{c.KeyFunc()}
	accepted := jwtsecret.New(c.Secret, c.SecretPrevious, nil).Accepted()
	if len(accepted) < 2 {
		return funcs
	}
	previous := []byte(accepted[1])
	return append(funcs, func(token *jwt.Token) (interface{}, error) {
		if token.Header["alg"] != jwt.SigningMethodHS256.Name {
			return nil, fmt.Errorf("the previous secret verifies only %s tokens", jwt.SigningMethodHS256.Name)
		}
		return previous, nil
	})
}
