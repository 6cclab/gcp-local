package apigateway_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	"github.com/aws/aws-sdk-go-v2/service/apigateway/types"
	apigwv2 "github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/apigateway"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/logs"
	"github.com/6cclab/stackyard/pkg/aws/sqs"
)

const account = "000000000000"

// fakeLambda stands in for the Lambda runtime: functions are Go funcs.
type fakeLambda struct {
	mu       sync.Mutex
	handlers map[string]func(payload []byte) (out string, functionError string)
	calls    map[string]int
	last     map[string][]byte
}

func (f *fakeLambda) on(name string, h func(payload []byte) (string, string)) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	arn := "arn:aws:lambda:us-east-1:" + account + ":function:" + name
	f.handlers[arn] = h
	return arn
}

func (f *fakeLambda) count(arn string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[arn]
}

func (f *fakeLambda) lastPayload(arn string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var m map[string]any
	json.Unmarshal(f.last[arn], &m)
	return m
}

func (f *fakeLambda) Invoke(ctx context.Context, arn string, payload []byte) ([]byte, string, error) {
	f.mu.Lock()
	h, ok := f.handlers[arn]
	f.calls[arn]++
	f.last[arn] = append([]byte(nil), payload...)
	f.mu.Unlock()
	if !ok {
		return nil, "", errors.New("Function not found: " + arn)
	}
	out, fnErr := h(payload)
	return []byte(out), fnErr, nil
}

// fakeLogs records what API Gateway writes to CloudWatch Logs.
type fakeLogs struct {
	mu    sync.Mutex
	lines map[string][]string
}

func (f *fakeLogs) Write(ctx context.Context, account, region, group, stream string, events []logs.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range events {
		f.lines[group] = append(f.lines[group], e.Message)
	}
	return nil
}

func (f *fakeLogs) get(group string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lines[group]...)
}

// fakeVerifier is a Cognito stand-in: it signs and checks RS256 tokens with a
// key made for the test.
type fakeVerifier struct {
	key   *rsa.PrivateKey
	clock *awstest.Clock
}

const poolARN = "arn:aws:cognito-idp:us-east-1:" + account + ":userpool/us-east-1_pool1"

func (v *fakeVerifier) token(t *testing.T, claims map[string]any) string {
	t.Helper()
	enc := func(x any) string {
		b, _ := json.Marshal(x)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	if _, ok := claims["iss"]; !ok {
		claims["iss"] = "https://cognito-idp.us-east-1.amazonaws.com/us-east-1_pool1"
	}
	if _, ok := claims["exp"]; !ok {
		claims["exp"] = v.clock.Now().Add(time.Hour).Unix()
	}
	signing := enc(map[string]any{"alg": "RS256", "kid": "k1"}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, v.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (v *fakeVerifier) VerifyToken(ctx context.Context, pool, token string) (map[string]any, error) {
	if pool != poolARN {
		return nil, errors.New("unknown pool")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&v.key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		return nil, err
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, err
	}
	if claims["iss"] != "https://cognito-idp.us-east-1.amazonaws.com/us-east-1_pool1" {
		return nil, errors.New("wrong issuer")
	}
	if exp, _ := claims["exp"].(float64); int64(exp) <= v.clock.Now().Unix() {
		return nil, errors.New("expired")
	}
	return claims, nil
}

type env struct {
	t        *testing.T
	st       *awstest.Stack
	clock    *awstest.Clock
	svc      *apigateway.Service
	c        *apigw.Client
	v2       *apigwv2.Client
	rolls    atomic.Value // func() float64, the random number canaries split traffic with
	lambda   *fakeLambda
	logs     *fakeLogs
	verifier *fakeVerifier
	noCog    bool
}

func start(t *testing.T) *env {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, st: st, clock: clock,
		lambda:   &fakeLambda{handlers: map[string]func([]byte) (string, string){}, calls: map[string]int{}, last: map[string][]byte{}},
		logs:     &fakeLogs{lines: map[string][]string{}},
		verifier: &fakeVerifier{key: key, clock: clock}}
	queues := sqs.Open(st.StateDir, clock.Now)
	t.Cleanup(func() { queues.Close() })
	st.Edge.Handle("sqs", queues.Handler(), sqs.TargetPrefix)
	e.svc = apigateway.Open(st.StateDir, apigateway.Options{
		Now: clock.Now, Logs: e.logs, Endpoint: func() string { return st.URL },
		Lambda: func() apigateway.Lambda { return e.lambda },
		Verifier: func() awslocal.TokenVerifier {
			if e.noCog {
				return nil
			}
			return e.verifier
		},
		Edge: func() http.Handler { return st.Edge },
		Rand: func() float64 { return e.rolls.Load().(func() float64)() },
		// The VPC endpoints EC2 would have: one in vpc-1.
		VPCEndpoint: func(account, region, id string) (string, bool) {
			return "vpc-1", id == "vpce-abc" || id == "vpce-other"
		},
	})
	e.rolls.Store(func() float64 { return 0.99 })
	t.Cleanup(func() { e.svc.Close() })
	st.Edge.Handle("apigateway", e.svc.Handler())
	st.Edge.Handle("apigatewayv2", e.svc.HTTPHandler())
	e.svc.RegisterGateways(st.Edge, true, true)
	e.c = apigw.NewFromConfig(st.Config())
	e.v2 = apigwv2.NewFromConfig(st.Config())
	return e
}

func (e *env) ctx() context.Context { return context.Background() }

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func lambdaURI(arn string) string {
	return "arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/" + arn + "/invocations"
}

// newAPI makes a REST API and returns its id and root resource id.
func (e *env) newAPI(name string) (string, string) {
	e.t.Helper()
	out, err := e.c.CreateRestApi(e.ctx(), &apigw.CreateRestApiInput{Name: aws.String(name)})
	e.must(err)
	return aws.ToString(out.Id), aws.ToString(out.RootResourceId)
}

func (e *env) resource(api, parent, part string) string {
	e.t.Helper()
	out, err := e.c.CreateResource(e.ctx(), &apigw.CreateResourceInput{RestApiId: &api, ParentId: &parent, PathPart: &part})
	e.must(err)
	return aws.ToString(out.Id)
}

// route adds a method with its integration.
func (e *env) route(api, res, method string, m *apigw.PutMethodInput, i *apigw.PutIntegrationInput) {
	e.t.Helper()
	if m == nil {
		m = &apigw.PutMethodInput{}
	}
	m.RestApiId, m.ResourceId, m.HttpMethod = &api, &res, &method
	if m.AuthorizationType == nil {
		m.AuthorizationType = aws.String("NONE")
	}
	_, err := e.c.PutMethod(e.ctx(), m)
	e.must(err)
	if i != nil {
		i.RestApiId, i.ResourceId, i.HttpMethod = &api, &res, &method
		_, err = e.c.PutIntegration(e.ctx(), i)
		e.must(err)
	}
}

func (e *env) proxy(api, res, method, arn string) {
	e.t.Helper()
	e.route(api, res, method, nil, &apigw.PutIntegrationInput{Type: types.IntegrationTypeAwsProxy, IntegrationHttpMethod: aws.String("POST"), Uri: aws.String(lambdaURI(arn))})
}

func (e *env) mock(api, res, method, requestTemplate string, m *apigw.PutMethodInput) {
	e.t.Helper()
	if requestTemplate == "" {
		requestTemplate = `{"statusCode": 200}`
	}
	e.route(api, res, method, m, &apigw.PutIntegrationInput{Type: types.IntegrationTypeMock, RequestTemplates: map[string]string{"application/json": requestTemplate}})
}

func (e *env) integrationResponse(api, res, method, status, pattern string, params, templates map[string]string) {
	e.t.Helper()
	in := &apigw.PutIntegrationResponseInput{RestApiId: &api, ResourceId: &res, HttpMethod: &method, StatusCode: &status,
		ResponseParameters: params, ResponseTemplates: templates}
	if pattern != "" {
		in.SelectionPattern = &pattern
	}
	_, err := e.c.PutIntegrationResponse(e.ctx(), in)
	e.must(err)
	headers := map[string]bool{}
	for k := range params {
		headers[k] = false
	}
	_, err = e.c.PutMethodResponse(e.ctx(), &apigw.PutMethodResponseInput{RestApiId: &api, ResourceId: &res, HttpMethod: &method, StatusCode: &status, ResponseParameters: headers})
	e.must(err)
}

func (e *env) deploy(api, stage string, vars map[string]string) string {
	e.t.Helper()
	out, err := e.c.CreateDeployment(e.ctx(), &apigw.CreateDeploymentInput{RestApiId: &api, StageName: &stage, Variables: vars})
	e.must(err)
	return aws.ToString(out.Id)
}

type response struct {
	status int
	header http.Header
	body   string
}

func (r response) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.body), &m); err != nil {
		t.Fatalf("body %q isn't a JSON object: %v", r.body, err)
	}
	return m
}

// call sends a request to a stage by its path form.
func (e *env) call(method, api, stage, path, body string, header map[string]string) response {
	e.t.Helper()
	return e.send(method, e.st.URL+"/_aws-local/execute-api/"+api+"/"+stage+path, "", body, header)
}

func (e *env) get(api, stage, path string, header ...string) response {
	e.t.Helper()
	h := map[string]string{}
	for i := 0; i+1 < len(header); i += 2 {
		h[header[i]] = header[i+1]
	}
	return e.call("GET", api, stage, path, "", h)
}

// callHost sends a request by the host form: the API's own hostname, sent to
// the edge's address.
func (e *env) callHost(method, api, stage, path, body string, header map[string]string) response {
	e.t.Helper()
	return e.send(method, e.st.URL+"/"+stage+path, api+".execute-api.us-east-1.localhost", body, header)
}

func (e *env) send(method, url, host, body string, header map[string]string) response {
	e.t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	e.must(err)
	if host != "" {
		req.Host = host
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	e.must(err)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	e.must(err)
	return response{res.StatusCode, res.Header, string(data)}
}

func expect(t *testing.T, r response, status int, bodyContains string) {
	t.Helper()
	if r.status != status || !strings.Contains(r.body, bodyContains) {
		t.Fatalf("got %d %q, want %d containing %q", r.status, r.body, status, bodyContains)
	}
}

var _ = fmt.Sprint
