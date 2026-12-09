// Package cognito emulates Amazon Cognito: user pools (awsJson 1.1, signing
// name cognito-idp) and identity pools (awsJson 1.1, signing name
// cognito-identity).
//
// A user pool signs up, confirms and signs in users, with SRP, passwords,
// custom challenges, MFA and Lambda triggers. It issues real RS256 JWTs, signed
// with a key made when the pool is created and published at
// <endpoint>/<poolId>/.well-known/jwks.json. Verification codes, temporary
// passwords and MFA codes go to the outbox as email or SMS records.
//
// An identity pool trades a user pool's ID token for temporary credentials
// from aws-local's STS.
//
// Cognito's resources have no account in their IDs, and some calls are made
// without credentials (SignUp, InitiateAuth, GetId). Those calls find the
// pool or client by its ID in any account's state, trying the caller's
// account first.
package cognito

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// TargetPrefix is the X-Amz-Target prefix of the user pool API.
const TargetPrefix = "AWSCognitoIdentityProviderService"

// Options are what a Service needs from its surroundings.
type Options struct {
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Rand supplies randomness for codes, IDs, SRP values and keys; nil is
	// crypto/rand.
	Rand io.Reader
	// NewKey makes a pool's signing key; nil makes a 2048-bit RSA key from
	// Rand. Tests supply a fixed key to skip the key generation.
	NewKey func() (*rsa.PrivateKey, error)
	// Targets invokes the Lambda functions that triggers name.
	Targets *awslocal.Targets
	// Endpoint is the edge's URL, which is the host of the issuer in tokens.
	Endpoint func() string
}

// Service is the user pool API.
type Service struct {
	awslocal.OutboxStore
	stateDir string
	dbs      *awslocal.DBs
	now      func() time.Time
	targets  *awslocal.Targets
	endpoint func() string
	newKey   func() (*rsa.PrivateKey, error)
	table    *protocol.Table

	randMu sync.Mutex
	random io.Reader

	// mu serializes changes to a user, which are read-modify-write. It is
	// never held while a trigger runs.
	mu   sync.Mutex
	keys sync.Map // pool ID -> *rsa.PrivateKey
}

// Open opens the user pool state under stateDir.
func Open(stateDir string, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Rand == nil {
		opts.Rand = rand.Reader
	}
	s := &Service{stateDir: stateDir, now: opts.Now, targets: opts.Targets, endpoint: opts.Endpoint,
		newKey: opts.NewKey, table: protocol.NewTable("cognito-idp"), random: opts.Rand}
	s.dbs = awslocal.NewDBs(stateDir, "cognito", steps)
	s.OutboxStore = awslocal.OutboxStore{DBs: s.dbs, Service: "cognito"}
	s.registerPools()
	s.registerClients()
	s.registerResources()
	s.registerUsers()
	s.registerAdmin()
	s.registerGroups()
	s.registerAuth()
	s.registerMFA()
	s.registerBranding()
	s.registerImports()
	s.registerDevices()
	s.registerRisk()
	s.registerPasskeys()
	s.registerFederation()
	return s
}

// Close closes the databases.
func (s *Service) Close() error { return s.dbs.Close() }

// Table is the user pool operations.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves the user pool API over awsJson 1.1.
func (s *Service) Handler() http.Handler {
	handler := protocol.JSONHandler(s.table, TargetPrefix, "1.1")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), remoteAddrKey{}, r.RemoteAddr)))
	})
}

// UnsignedTargets are the operations Cognito accepts without credentials, as
// the SDKs send them.
var UnsignedTargets = []string{"SignUp", "ConfirmSignUp", "ResendConfirmationCode", "ForgotPassword",
	"ConfirmForgotPassword", "InitiateAuth", "RespondToAuthChallenge", "UpdateAuthEventFeedback", "GetId"}

// scope is the account a request works in, and its database.
type scope struct {
	account string
	db      *sql.DB
}

func (s *Service) scopeFor(account string) (scope, error) {
	db, err := s.dbs.For(account)
	return scope{account, db}, err
}

// accounts lists the accounts to search for an ID that carries none: the
// caller's first, then every account with state.
func (s *Service) accounts(ctx context.Context) []string {
	var out []string
	if c, ok := callerOf(ctx); ok {
		out = append(out, c.Account)
	}
	all, _ := awslocal.ListAccounts(s.stateDir)
	for _, a := range all {
		if len(out) == 0 || a != out[0] {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		out = append(out, awslocal.DefaultAccount)
	}
	return out
}

// callerOf is the request's caller; ok is false outside a request.
func callerOf(ctx context.Context) (c protocol.Caller, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return protocol.CallerFrom(ctx), true
}

// callerAccount is the account of the request's caller.
func callerAccount(ctx context.Context) string {
	if c, ok := callerOf(ctx); ok {
		return c.Account
	}
	return awslocal.DefaultAccount
}

// pool loads a pool in the caller's account. Signed calls use this.
func (s *Service) pool(ctx context.Context, id string) (scope, *poolRecord, error) {
	sc, err := s.scopeFor(callerAccount(ctx))
	if err != nil {
		return sc, nil, err
	}
	p, err := s.loadPool(ctx, sc, id)
	return sc, p, err
}

func (s *Service) loadPool(ctx context.Context, sc scope, id string) (*poolRecord, error) {
	p, err := getObj[poolRecord](ctx, sc.db, id, "pool", id)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, poolNotFound(id)
	}
	if k, ok := s.keys.Load(id); ok {
		p.key = k.(*rsa.PrivateKey)
	} else {
		if p.key, err = parseKey(p.KeyDER); err != nil {
			return nil, err
		}
		s.keys.Store(id, p.key)
	}
	return p, nil
}

// findPool finds a pool by ID in any account. Calls made without
// credentials, and the HTTP endpoints, use this.
func (s *Service) findPool(ctx context.Context, id string) (scope, *poolRecord, error) {
	if !isPoolID(id) {
		return scope{}, nil, poolNotFound(id)
	}
	for _, account := range s.accounts(ctx) {
		sc, err := s.scopeFor(account)
		if err != nil {
			return sc, nil, err
		}
		p, err := s.loadPool(ctx, sc, id)
		if err == nil {
			return sc, p, nil
		}
		var pe *protocol.Error
		if !errors.As(err, &pe) {
			return sc, nil, err
		}
	}
	return scope{}, nil, poolNotFound(id)
}

// findClient finds an app client by ID in any account, with its pool.
func (s *Service) findClient(ctx context.Context, id string) (scope, *poolRecord, *userPoolClient, error) {
	for _, account := range s.accounts(ctx) {
		sc, err := s.scopeFor(account)
		if err != nil {
			return sc, nil, nil, err
		}
		c, poolID, err := findObj[userPoolClient](ctx, sc.db, "client", id)
		if err != nil {
			return sc, nil, nil, err
		}
		if c == nil {
			continue
		}
		p, err := s.loadPool(ctx, sc, poolID)
		return sc, p, c, err
	}
	return scope{}, nil, nil, clientNotFound(id)
}

// poolAndClient loads a pool and one of its clients in the caller's account.
func (s *Service) poolAndClient(ctx context.Context, poolID, clientID string) (scope, *poolRecord, *userPoolClient, error) {
	sc, p, err := s.pool(ctx, poolID)
	if err != nil {
		return sc, nil, nil, err
	}
	c, err := getObj[userPoolClient](ctx, sc.db, poolID, "client", clientID)
	if err != nil {
		return sc, nil, nil, err
	}
	if c == nil {
		return sc, nil, nil, clientNotFound(clientID)
	}
	return sc, p, c, nil
}

func (s *Service) newSigningKey() (*rsa.PrivateKey, string, error) {
	var key *rsa.PrivateKey
	var err error
	if s.newKey != nil {
		key, err = s.newKey()
	} else {
		s.randMu.Lock()
		key, err = rsa.GenerateKey(s.random, 2048)
		s.randMu.Unlock()
	}
	if err != nil {
		return nil, "", err
	}
	return key, s.randString(poolIDChars+"+/", 43) + "=", nil
}

// issuer is the iss of the pool's tokens.
func (s *Service) issuer(poolID string) string {
	base := ""
	if s.endpoint != nil {
		base = s.endpoint()
	}
	if base == "" {
		base = "http://localhost:" + fmt.Sprint(awslocal.DefaultPort)
	}
	return strings.TrimSuffix(base, "/") + "/" + poolID
}

func (s *Service) read(n int) []byte {
	b := make([]byte, n)
	s.randMu.Lock()
	defer s.randMu.Unlock()
	if _, err := io.ReadFull(s.random, b); err != nil {
		panic("cognito: no randomness: " + err.Error())
	}
	return b
}

// randString is n random characters of alphabet.
func (s *Service) randString(alphabet string, n int) string {
	b := s.read(n)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

func (s *Service) uuid() string {
	b := s.read(16)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// code is a six digit verification code.
func (s *Service) code() string {
	b := s.read(4)
	n := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	return fmt.Sprintf("%06d", n%1000000)
}

func (s *Service) token(n int) string {
	return base64.RawURLEncoding.EncodeToString(s.read(n))
}

// VerifyToken implements awslocal.TokenVerifier.
func (s *Service) VerifyToken(ctx context.Context, poolARN, token string) (map[string]any, error) {
	a, err := awslocal.ParseARN(poolARN)
	if err != nil || a.Service != "cognito-idp" || !strings.HasPrefix(a.Resource, "userpool/") {
		return nil, fmt.Errorf("%q isn't a user pool ARN", poolARN)
	}
	poolID := strings.TrimPrefix(a.Resource, "userpool/")
	sc, err := s.scopeFor(a.Account)
	if err != nil {
		return nil, err
	}
	p, err := s.loadPool(ctx, sc, poolID)
	if err != nil {
		return nil, err
	}
	return s.verify(p, token)
}

var _ awslocal.TokenVerifier = (*Service)(nil)

// verify checks a token against the pool's key: the signature, that it
// names the pool as its issuer, and that it hasn't expired.
func (s *Service) verify(p *poolRecord, token string) (map[string]any, error) {
	claims, err := verifyJWT(&p.key.PublicKey, p.KeyID, token)
	if err != nil {
		return nil, err
	}
	if iss, _ := claims["iss"].(string); iss != "" && !strings.HasSuffix(iss, "/"+p.Pool.Id) {
		return nil, fmt.Errorf("the token's issuer %q isn't pool %s", iss, p.Pool.Id)
	}
	exp, ok := claimNumber(claims, "exp")
	if !ok || s.now().Unix() >= exp {
		return nil, jwt.ErrTokenExpired
	}
	return claims, nil
}
