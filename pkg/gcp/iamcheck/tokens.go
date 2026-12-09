package iamcheck

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Bearer tokens gcp-local accepts in enforce mode:
//
//	gcp-local:admin                        gcp-local itself; passes every check
//	owner                                  the Firebase emulators' admin token;
//	                                       the same as gcp-local:admin
//	gcp-local:user:EMAIL                   a user, with no sign-in
//	gcp-local:serviceAccount:EMAIL         a service account, with no sign-in
//	gcp-local-token-...                    issued by generateAccessToken, or by
//	                                       the token endpoint for a key file
//	a JWT signed with a service account key (the self-signed form
//	                                       Google's libraries send)
//
// No token is an anonymous caller. Anything else is rejected.

// AdminToken is the bearer token of gcp-local's own calls and of Terraform
// runs started by `stackyard gcp terraform`.
const AdminToken = "gcp-local:admin"

// OwnerToken is the Firebase emulators' admin token: firebase-tools sends
// it to every http:// endpoint (so to gcp-local, from `stackyard gcp firebase`),
// as the Firebase Admin SDK does to an emulator. It passes every check, as
// AdminToken does.
const OwnerToken = "owner"

const (
	shortcutPrefix = "gcp-local:"
	issuedPrefix   = "gcp-local-token-"
	// TokenLifetime is how long an issued access token lasts, as Google's.
	TokenLifetime = time.Hour
)

// ErrBadToken is returned for a token gcp-local doesn't recognise.
var ErrBadToken = errors.New("unknown access token")

// Tokens issues and resolves access tokens.
type Tokens struct {
	now  func() time.Time
	rand io.Reader

	// VerifyJWT checks a token that is a JWT signed with a service account
	// key and returns the account's email. Nil rejects JWTs.
	VerifyJWT func(jwt string) (email string, err error)

	mu     sync.Mutex
	issued map[string]issuedToken
}

type issuedToken struct {
	member  string
	also    []string
	expires time.Time
}

// NewTokens returns a token store. now and randomness are injected for
// tests; nil means time.Now and crypto/rand.
func NewTokens(now func() time.Time, randomness io.Reader) *Tokens {
	if now == nil {
		now = time.Now
	}
	if randomness == nil {
		randomness = rand.Reader
	}
	return &Tokens{now: now, rand: randomness, issued: map[string]issuedToken{}}
}

// Issue returns an access token for a service account, and when it expires.
func (t *Tokens) Issue(serviceAccountEmail string, lifetime time.Duration) (string, time.Time, error) {
	b := make([]byte, 24)
	if _, err := io.ReadFull(t.rand, b); err != nil {
		return "", time.Time{}, err
	}
	token := issuedPrefix + base64.RawURLEncoding.EncodeToString(b)
	expires := t.now().Add(lifetime)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.issued[token] = issuedToken{member: "serviceAccount:" + serviceAccountEmail, expires: expires}
	return token, expires, nil
}

// IssueFederated returns an access token for a workload identity federation
// principal: member is its principal:// name, also the principalSet:// names
// that include it.
func (t *Tokens) IssueFederated(member string, also []string, lifetime time.Duration) (string, time.Time, error) {
	b := make([]byte, 24)
	if _, err := io.ReadFull(t.rand, b); err != nil {
		return "", time.Time{}, err
	}
	token := issuedPrefix + base64.RawURLEncoding.EncodeToString(b)
	expires := t.now().Add(lifetime)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.issued[token] = issuedToken{member: member, also: also, expires: expires}
	return token, expires, nil
}

// Resolve returns who a bearer token stands for. "" is anonymous.
func (t *Tokens) Resolve(token string) (Principal, error) {
	p, _, err := t.ResolveWithExpiry(token)
	return p, err
}

// ResolveWithExpiry also returns the expiration of an issued access token.
func (t *Tokens) ResolveWithExpiry(token string) (Principal, time.Time, error) {
	switch {
	case token == "":
		return Principal{}, time.Time{}, nil
	case token == AdminToken || token == OwnerToken:
		return Principal{Admin: true}, time.Time{}, nil
	case strings.HasPrefix(token, issuedPrefix):
		t.mu.Lock()
		defer t.mu.Unlock()
		it, ok := t.issued[token]
		if !ok || !t.now().Before(it.expires) {
			delete(t.issued, token)
			return Principal{}, time.Time{}, ErrBadToken
		}
		return Principal{Member: it.member, Also: it.also}, it.expires, nil
	case strings.HasPrefix(token, shortcutPrefix):
		kind, email, _ := strings.Cut(strings.TrimPrefix(token, shortcutPrefix), ":")
		if (kind == "user" || kind == "serviceAccount") && strings.Contains(email, "@") {
			return Principal{Member: kind + ":" + email}, time.Time{}, nil
		}
	case strings.Count(token, ".") == 2 && t.VerifyJWT != nil:
		if email, err := t.VerifyJWT(token); err == nil {
			return Principal{Member: "serviceAccount:" + email}, time.Time{}, nil
		}
	}
	return Principal{}, time.Time{}, ErrBadToken
}

// Internal returns a copy of c whose requests to the given host:port
// addresses (gcp-local's own services) carry AdminToken, unless they bring
// an Authorization header of their own. gcp-local's services call each
// other this way in enforce mode.
func Internal(c *http.Client, addrs ...string) *http.Client {
	if c == nil {
		c = &http.Client{}
	}
	out := *c
	base := out.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	out.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") == "" && slices.Contains(addrs, r.URL.Host) {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+AdminToken)
		}
		return base.RoundTrip(r)
	})
	return &out
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// BearerToken returns the token in a request's Authorization header, or "".
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}
