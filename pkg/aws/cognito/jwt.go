package cognito

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
)

var b64 = base64.RawURLEncoding

// signJWT makes an RS256 JWT with a kid header, as Cognito's tokens have.
func signJWT(key *rsa.PrivateKey, kid string, claims map[string]any) (string, error) {
	header, _ := json.Marshal(map[string]string{"kid": kid, "alg": "RS256"})
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signing := b64.EncodeToString(header) + "." + b64.EncodeToString(payload)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(nil, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + b64.EncodeToString(sig), nil
}

var errBadToken = errors.New("the token isn't a JWT signed with RS256")

// parseJWT splits a token and decodes its claims without checking anything.
func parseJWT(token string) (header, claims map[string]any, signing string, sig []byte, err error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, nil, "", nil, errBadToken
	}
	decode := func(s string, into *map[string]any) error {
		raw, err := b64.DecodeString(s)
		if err != nil {
			return errBadToken
		}
		return json.Unmarshal(raw, into)
	}
	if err = decode(parts[0], &header); err != nil {
		return nil, nil, "", nil, errBadToken
	}
	if err = decode(parts[1], &claims); err != nil {
		return nil, nil, "", nil, errBadToken
	}
	if sig, err = b64.DecodeString(parts[2]); err != nil {
		return nil, nil, "", nil, errBadToken
	}
	return header, claims, parts[0] + "." + parts[1], sig, nil
}

// verifyJWT checks an RS256 token's signature against pub. It doesn't look at
// the claims.
func verifyJWT(pub *rsa.PublicKey, kid, token string) (map[string]any, error) {
	header, claims, signing, sig, err := parseJWT(token)
	if err != nil {
		return nil, err
	}
	if header["alg"] != "RS256" {
		return nil, errBadToken
	}
	if kid != "" && header["kid"] != kid {
		return nil, errors.New("the token was signed with another key")
	}
	sum := sha256.Sum256([]byte(signing))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return nil, errors.New("the token's signature doesn't match")
	}
	return claims, nil
}

// claimNumber reads a numeric claim.
func claimNumber(claims map[string]any, name string) (int64, bool) {
	f, ok := claims[name].(float64)
	return int64(f), ok
}

func marshalKey(key *rsa.PrivateKey) ([]byte, error) { return x509.MarshalPKCS8PrivateKey(key) }

func parseKey(der []byte) (*rsa.PrivateKey, error) {
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("the stored key isn't an RSA key")
	}
	return rk, nil
}

// jwk is one key of a JWKS document.
func jwk(pub *rsa.PublicKey, kid string) map[string]string {
	return map[string]string{
		"alg": "RS256", "e": b64.EncodeToString(big.NewInt(int64(pub.E)).Bytes()), "kid": kid,
		"kty": "RSA", "n": b64.EncodeToString(pub.N.Bytes()), "use": "sig",
	}
}
