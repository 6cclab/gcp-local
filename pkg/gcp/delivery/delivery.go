// Package delivery holds what services that send requests for you (Cloud
// Tasks, Cloud Scheduler) share: the tokens they attach, their retry
// backoff, and how they record an HTTP answer.
package delivery

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"google.golang.org/genproto/googleapis/rpc/code"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
)

// The local issuer shares a signing key among services in this process.
var signingKey = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
})

// IDToken issues a local ID token with Google's service account claims.
func IDToken(email, audience string, now time.Time) string {
	enc := base64.RawURLEncoding
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "gcp-local"})
	sum := sha256.Sum256([]byte(email))
	claims, _ := json.Marshal(map[string]any{
		"iss": "https://accounts.google.com", "aud": audience, "azp": email, "email": email, "email_verified": true,
		"sub": fmt.Sprintf("1%020d", binary.BigEndian.Uint64(sum[:8])), "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	key, err := signingKey()
	if err != nil {
		return ""
	}
	unsigned := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	hash := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
	if err != nil {
		return ""
	}
	return unsigned + "." + enc.EncodeToString(sig)
}

// VerifyOIDC verifies the local issuer's signature, audience, and expiration.
func VerifyOIDC(token, audience string, now time.Time) (string, error) {
	bad := errors.New("invalid identity token")
	parts := strings.Split(token, ".")
	if len(parts) != 3 || audience == "" {
		return "", bad
	}
	key, err := signingKey()
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, hash[:], sig) != nil {
		return "", bad
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Iss   string `json:"iss"`
		Email string `json:"email"`
		Aud   string `json:"aud"`
		Exp   int64  `json:"exp"`
		Iat   int64  `json:"iat"`
	}
	if err != nil || json.Unmarshal(payload, &claims) != nil || claims.Iss != "https://accounts.google.com" ||
		claims.Aud != audience || claims.Email == "" || now.Unix() >= claims.Exp || now.Unix() < claims.Iat {
		return "", bad
	}
	return claims.Email, nil
}

// AccessToken is the OAuth access token a request made as a service account
// carries. OAuth tokens are for calling Google APIs; gcp-local's accept
// this one as that account when IAM is enforced (pkg/gcp/iamcheck), and an app
// sees an opaque token, as with Google's.
func AccessToken(email string) string { return "gcp-local:serviceAccount:" + email }

// Backoff is how long to wait before retry number n (1 for the first retry),
// as Cloud Tasks and Cloud Scheduler document it: minB doubled doublings
// times, then growing by that last step each time, never above maxB. With
// 10s, 300s and 3 doublings: 10s, 20s, 40s, 80s, 160s, 240s, 300s, 300s, …
func Backoff(n int, minB, maxB time.Duration, doublings int) time.Duration {
	var wait float64
	if n-1 <= doublings {
		wait = float64(minB) * math.Pow(2, float64(n-1))
	} else {
		wait = float64(minB) * math.Pow(2, float64(doublings)) * float64(n-doublings)
	}
	if wait > float64(maxB) || math.IsInf(wait, 0) {
		return maxB
	}
	return time.Duration(wait)
}

// HTTPStatus is the status a delivery records for an HTTP answer.
func HTTPStatus(httpCode int) *statuspb.Status {
	c := code.Code_UNKNOWN
	switch {
	case httpCode >= 200 && httpCode < 300:
		c = code.Code_OK
	case httpCode == 400:
		c = code.Code_INVALID_ARGUMENT
	case httpCode == 401:
		c = code.Code_UNAUTHENTICATED
	case httpCode == 403:
		c = code.Code_PERMISSION_DENIED
	case httpCode == 404:
		c = code.Code_NOT_FOUND
	case httpCode == 409:
		c = code.Code_ABORTED
	case httpCode == 429:
		c = code.Code_RESOURCE_EXHAUSTED
	case httpCode == 501:
		c = code.Code_UNIMPLEMENTED
	case httpCode == 503:
		c = code.Code_UNAVAILABLE
	case httpCode == 504:
		c = code.Code_DEADLINE_EXCEEDED
	case httpCode >= 500:
		c = code.Code_INTERNAL
	}
	return &statuspb.Status{Code: int32(c), Message: strings.TrimSpace(fmt.Sprintf("HTTP %d %s", httpCode, http.StatusText(httpCode)))}
}

// NoAnswer is the status of a request that got no answer.
func NoAnswer() *statuspb.Status {
	return &statuspb.Status{Code: int32(code.Code_UNAVAILABLE), Message: "The request didn't get a response before its deadline, or couldn't connect."}
}
