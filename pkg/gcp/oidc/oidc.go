// Package oidc signs the OpenID Connect ID tokens gcp-local sends for a
// service account (Cloud Tasks and Cloud Scheduler OIDC tokens), serves the
// public key that verifies them, and verifies them.
//
// Google signs these tokens with its own keys, which gcp-local can't. It
// signs with one RSA key of its own instead, kept in the state directory, and
// serves it as a JWKS at /oauth2/v3/certs on the gateway: the path Google's
// libraries read (https://www.googleapis.com/oauth2/v3/certs). Point a
// verifier's certs URL, or its HTTP client, at the gateway and the tokens
// check out. Claims are Google's: iss https://accounts.google.com, aud, azp,
// email, email_verified, sub, iat and exp.
package oidc

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// KeyFile holds the signing key, in the state directory.
const KeyFile = "oidc.key"

// Issuer is the iss claim, as Google's ID tokens have it.
const Issuer = "https://accounts.google.com"

// TokenLifetime is how long a token is valid, as Google's.
const TokenLifetime = time.Hour

// CertsPath is where the gateway serves the JWKS, below the /oauth2 mount.
const CertsPath = "/v3/certs"

// Signer signs and verifies ID tokens.
type Signer struct {
	key *rsa.PrivateKey
	kid string
	now func() time.Time
}

// Open loads the signing key from stateDir, making one the first time. now is
// the clock used when verifying; nil means time.Now.
func Open(stateDir string, now func() time.Time) (*Signer, error) {
	if now == nil {
		now = time.Now
	}
	path := filepath.Join(stateDir, KeyFile)
	var key *rsa.PrivateKey
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		block, _ := pem.Decode(data)
		if block == nil {
			return nil, fmt.Errorf("%s isn't a PEM file: delete it and gcp-local makes a new key", path)
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%s isn't an RSA key", path)
		}
		key = rk
	case errors.Is(err, os.ErrNotExist):
		if key, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	sum := sha256.Sum256(key.N.Bytes())
	return &Signer{key: key, kid: fmt.Sprintf("%x", sum[:10]), now: now}, nil
}

var enc = base64.RawURLEncoding

// IDToken returns a signed ID token for a service account and an audience,
// valid for an hour from now. Its signature is RS256.
func (s *Signer) IDToken(email, audience string, now time.Time) string {
	sum := sha256.Sum256([]byte(email))
	return s.signJWT(map[string]any{
		"iss": Issuer, "aud": audience, "azp": email, "email": email, "email_verified": true,
		"sub": fmt.Sprintf("1%020d", binary.BigEndian.Uint64(sum[:8])), "iat": now.Unix(), "exp": now.Add(TokenLifetime).Unix(),
	})
}

func (s *Signer) IAPAssertion(email, subject, audience string, now time.Time) string {
	return s.signJWT(map[string]any{
		"iss": "https://cloud.google.com/iap", "aud": audience, "email": email, "sub": subject,
		"iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix(),
	})
}

func (s *Signer) signJWT(values map[string]any) string {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": s.kid})
	claims, _ := json.Marshal(values)
	signed := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	h := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, h[:])
	if err != nil {
		panic(err) // a 2048-bit key signing a SHA-256 hash can't fail
	}
	return signed + "." + enc.EncodeToString(sig)
}

// Claims are the claims of a verified token.
type Claims struct {
	Issuer          string `json:"iss"`
	Audience        string `json:"aud"`
	Subject         string `json:"sub"`
	Email           string `json:"email"`
	EmailVerified   bool   `json:"email_verified"`
	AuthorizedParty string `json:"azp"`
	IssuedAt        int64  `json:"iat"`
	Expires         int64  `json:"exp"`
}

// VerifyOIDC checks a token this signer made: its RS256 signature, its
// issuer, that audience is its aud claim (an empty audience skips that check),
// and that it hasn't expired. It returns the claims. Cloud Run services and
// functions use it to check the caller of an invoker-protected service.
func (s *Signer) VerifyOIDC(token, audience string) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("the token isn't a JWT")
	}
	var header struct{ Alg, Kid string }
	var claims Claims
	for i, dst := range []any{&header, &claims} {
		raw, err := enc.DecodeString(parts[i])
		if err != nil || json.Unmarshal(raw, dst) != nil {
			return nil, errors.New("the token can't be read")
		}
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("the token's signature can't be read")
	}
	if header.Alg != "RS256" || header.Kid != s.kid {
		return nil, errors.New("the token wasn't signed by gcp-local")
	}
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&s.key.PublicKey, crypto.SHA256, h[:], sig); err != nil {
		return nil, errors.New("the token's signature doesn't match")
	}
	if claims.Issuer != Issuer {
		return nil, fmt.Errorf("the token's issuer is %q, not %s", claims.Issuer, Issuer)
	}
	if audience != "" && claims.Audience != audience {
		return nil, fmt.Errorf("the token's audience is %q, not %q", claims.Audience, audience)
	}
	if !s.now().Before(time.Unix(claims.Expires, 0)) {
		return nil, errors.New("the token has expired")
	}
	return &claims, nil
}

// JWKS is the public key as a JSON Web Key Set.
func (s *Signer) JWKS() []byte {
	e := big.NewInt(int64(s.key.E)).Bytes()
	out, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": s.kid,
		"n": enc.EncodeToString(s.key.N.Bytes()), "e": enc.EncodeToString(e),
	}}})
	return out
}

// Handler serves the JWKS at CertsPath, and sends every other path to next
// (nil answers 404). Mount it at /oauth2 on the gateway.
func (s *Signer) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == CertsPath && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			w.Header().Set("Content-Type", "application/json; charset=UTF-8")
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.Write(s.JWKS())
			return
		}
		if next == nil {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
