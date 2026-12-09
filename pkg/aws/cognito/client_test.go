package cognito_test

import (
	"context"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidentity "github.com/aws/aws-sdk-go-v2/service/cognitoidentity"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/aws/smithy-go"
	"github.com/golang-jwt/jwt/v5"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/cognito"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

const (
	account = awslocal.DefaultAccount
	region  = awslocal.DefaultRegion
	// strong is a password that passes the default policy.
	strong = "Passw0rd!"
)

var (
	keyOnce sync.Once
	testKey *rsa.PrivateKey
)

// key is the one signing key every test pool uses, so pools cost no key
// generation.
func key() (*rsa.PrivateKey, error) {
	var err error
	keyOnce.Do(func() { testKey, err = rsa.GenerateKey(rand.NewChaCha8([32]byte{1}), 2048) })
	if testKey == nil {
		return nil, errors.New("no test key")
	}
	return testKey, err
}

type fakeLambda struct {
	mu       sync.Mutex
	handlers map[string]func(ev map[string]any) (map[string]any, error)
	calls    []map[string]any
}

// on makes the function named name answer events: fn changes the event and
// returns the response it wants, or an error the function fails with.
func (f *fakeLambda) on(name string, fn func(ev map[string]any) (map[string]any, error)) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.handlers == nil {
		f.handlers = map[string]func(map[string]any) (map[string]any, error){}
	}
	f.handlers[name] = fn
	return "arn:aws:lambda:" + region + ":" + account + ":function:" + name
}

// respond is an on handler that sets the event's response fields.
func (f *fakeLambda) respond(name string, response map[string]any) string {
	return f.on(name, func(ev map[string]any) (map[string]any, error) { return response, nil })
}

func (f *fakeLambda) Receive(context.Context, string, awslocal.Message) error { return nil }

func (f *fakeLambda) InvokeTarget(_ context.Context, arn string, payload []byte) ([]byte, error) {
	name := arn[strings.LastIndex(arn, ":")+1:]
	f.mu.Lock()
	fn := f.handlers[name]
	f.mu.Unlock()
	if fn == nil {
		return nil, fmt.Errorf("function not found: %s", arn)
	}
	var ev map[string]any
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.calls = append(f.calls, ev)
	f.mu.Unlock()
	resp, err := fn(ev)
	if err != nil {
		return nil, err
	}
	if resp != nil {
		ev["response"] = resp
	}
	return json.Marshal(ev)
}

// called returns the events a function received, oldest first.
func (f *fakeLambda) called(source string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, ev := range f.calls {
		if ev["triggerSource"] == source {
			out = append(out, ev)
		}
	}
	return out
}

type env struct {
	st     *awstest.Stack
	clock  *awstest.Clock
	svc    *cognito.Service
	id     *cognito.Identity
	lambda *fakeLambda
	idp    *cidp.Client
	ident  *cidentity.Client
	ctx    context.Context
}

func start(t *testing.T) *env {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	lambda := &fakeLambda{}
	targets := awslocal.NewTargets()
	targets.Register("lambda", lambda)
	svc := cognito.Open(st.StateDir, cognito.Options{Now: clock.Now, Rand: rand.NewChaCha8([32]byte{7}), NewKey: key,
		Targets: targets, Endpoint: func() string { return st.URL }})
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("cognito-idp", svc.Handler(), cognito.TargetPrefix)
	st.Edge.HandlePath(cognito.HTTPMatch, svc.HTTPHandler())
	stsSvc := sts.New(st.Creds, nil, clock.Now)
	st.Edge.Handle("sts", stsSvc.Handler())
	id := cognito.NewIdentity(svc, stsSvc)
	st.Edge.Handle("cognito-identity", id.Handler(), cognito.IdentityTargetPrefix)
	cfg := st.Config()
	return &env{st: st, clock: clock, svc: svc, id: id, lambda: lambda, ctx: context.Background(),
		idp: cidp.NewFromConfig(cfg), ident: cidentity.NewFromConfig(cfg)}
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func message(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorMessage()
	}
	return ""
}

// wantErr fails unless err is the API error code with msg in its message.
func wantErr(t *testing.T, err error, errCode, msg string) {
	t.Helper()
	if code(err) != errCode || !strings.Contains(message(err), msg) {
		t.Fatalf("error = %v, want %s containing %q", err, errCode, msg)
	}
}

func must[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// pool makes a pool that auto-verifies email, with configure changing the
// request, and returns its ID.
func (e *env) pool(t *testing.T, name string, configure func(in *cidp.CreateUserPoolInput)) string {
	t.Helper()
	in := &cidp.CreateUserPoolInput{PoolName: aws.String(name), AutoVerifiedAttributes: []types.VerifiedAttributeType{types.VerifiedAttributeTypeEmail}}
	if configure != nil {
		configure(in)
	}
	out, err := e.idp.CreateUserPool(e.ctx, in)
	if err != nil {
		t.Fatalf("CreateUserPool: %v", err)
	}
	return aws.ToString(out.UserPool.Id)
}

// client makes an app client with the sign-in flows tests use.
func (e *env) client(t *testing.T, poolID string, configure func(in *cidp.CreateUserPoolClientInput)) *types.UserPoolClientType {
	t.Helper()
	in := &cidp.CreateUserPoolClientInput{UserPoolId: aws.String(poolID), ClientName: aws.String("app"),
		ExplicitAuthFlows: []types.ExplicitAuthFlowsType{"ALLOW_USER_PASSWORD_AUTH", "ALLOW_USER_SRP_AUTH", "ALLOW_REFRESH_TOKEN_AUTH", "ALLOW_ADMIN_USER_PASSWORD_AUTH", "ALLOW_CUSTOM_AUTH"}}
	if configure != nil {
		configure(in)
	}
	return must[*cidp.CreateUserPoolClientOutput](t)(e.idp.CreateUserPoolClient(e.ctx, in)).UserPoolClient
}

// outbox returns the messages sent to an address, newest first.
func (e *env) outbox(t *testing.T, to string) []awslocal.OutboxMessage {
	t.Helper()
	return must[[]awslocal.OutboxMessage](t)(e.svc.Messages(e.ctx, account, region, awslocal.MessageFilter{To: to}))
}

// lastCode is the code in the newest message to an address.
func (e *env) lastCode(t *testing.T, to string) string {
	t.Helper()
	msgs := e.outbox(t, to)
	if len(msgs) == 0 {
		t.Fatalf("nothing was sent to %s", to)
	}
	c := msgs[0].Attributes["Code"]
	if c == "" || !strings.Contains(msgs[0].Body, c) {
		t.Fatalf("message to %s has no code: %+v", to, msgs[0])
	}
	return c
}

// signedUp makes a confirmed user with a password and returns their tokens.
func (e *env) confirmedUser(t *testing.T, poolID, clientID, email string) {
	t.Helper()
	_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: aws.String(clientID), Username: aws.String(email), Password: aws.String(strong),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(email)}}})
	ok(t, err)
	_, err = e.idp.AdminConfirmSignUp(e.ctx, &cidp.AdminConfirmSignUpInput{UserPoolId: aws.String(poolID), Username: aws.String(email)})
	ok(t, err)
}

func (e *env) signIn(t *testing.T, clientID, user, password string) *types.AuthenticationResultType {
	t.Helper()
	out, err := e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: aws.String(clientID), AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": user, "PASSWORD": password}})
	if err != nil {
		t.Fatalf("InitiateAuth(%s): %v", user, err)
	}
	if out.AuthenticationResult == nil {
		t.Fatalf("InitiateAuth(%s) gave the challenge %s", user, out.ChallengeName)
	}
	return out.AuthenticationResult
}

// jwks fetches the pool's published keys over HTTP and checks token against
// them, on the test clock.
func (e *env) verify(t *testing.T, poolID, token string) jwt.MapClaims {
	t.Helper()
	res, err := http.Get(e.st.URL + "/" + poolID + "/.well-known/jwks.json")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("jwks status = %d", res.StatusCode)
	}
	var doc struct {
		Keys []struct{ Kid, Kty, Alg, Use, N, E string }
	}
	ok(t, json.NewDecoder(res.Body).Decode(&doc))
	claims := jwt.MapClaims{}
	_, err = jwt.ParseWithClaims(token, claims, func(tok *jwt.Token) (any, error) {
		for _, k := range doc.Keys {
			if k.Kid != tok.Header["kid"] {
				continue
			}
			n := new(big.Int).SetBytes(must[[]byte](t)(base64URL(k.N)))
			e := new(big.Int).SetBytes(must[[]byte](t)(base64URL(k.E)))
			if k.Kty != "RSA" || k.Alg != "RS256" || k.Use != "sig" {
				t.Errorf("jwk = %+v", k)
			}
			return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
		}
		return nil, fmt.Errorf("no key %v in the JWKS", tok.Header["kid"])
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithTimeFunc(e.clock.Now))
	if err != nil {
		t.Fatalf("token doesn't verify against the JWKS: %v", err)
	}
	if want := e.st.URL + "/" + poolID; claims["iss"] != want {
		t.Errorf("iss = %v, want %s", claims["iss"], want)
	}
	return claims
}

// cognitoSecretHash is SECRET_HASH: base64 of HMAC-SHA256 under the client
// secret of the username followed by the client ID.
func cognitoSecretHash(secret, username, clientID string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(username + clientID))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// claimsOf reads a JWT's claims without checking its signature.
func claimsOf(t *testing.T, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("%q isn't a JWT", token)
	}
	raw := must[[]byte](t)(base64URL(parts[1]))
	var claims map[string]any
	ok(t, json.Unmarshal(raw, &claims))
	return claims
}

func base64URL(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

// testTOTP is RFC 6238 with SHA-1, six digits, 30 second steps, written
// apart from the service's.
func testTOTP(secret string, at time.Time) string {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		panic(err)
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(at.Unix()/30))
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[19] & 0xf
	n := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", n%1000000)
}
