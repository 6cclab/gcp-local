package stack_test

import (
	"archive/zip"
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	acm "github.com/aws/aws-sdk-go-v2/service/acm"
	cognito "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	cogtypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	lambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/6cclab/stackyard/pkg/aws/elbv2"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func elbFixed(body string) types.Action {
	return types.Action{Type: "fixed-response", FixedResponseConfig: &types.FixedResponseActionConfig{StatusCode: aws.String("200"), ContentType: aws.String("text/plain"), MessageBody: aws.String(body)}}
}

func TestELBLambdaIntegration(t *testing.T) {
	st, edge, _ := open(t)
	fake := st.Runtime().(*containerstest.Runtime)
	ctx := t.Context()
	client := elb.NewFromConfig(edge.Config())
	group := mustOK[*elb.CreateTargetGroupOutput](t)(client.CreateTargetGroup(ctx, &elb.CreateTargetGroupInput{Name: aws.String("lambda-test"), TargetType: "lambda"})).TargetGroups[0]
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var event struct {
				RequestContext struct {
					ELB struct{ TargetGroupArn string }
				}
				HTTPMethod, Path, Body          string
				IsBase64Encoded                 bool
				MultiValueHeaders               map[string][]string
				MultiValueQueryStringParameters map[string][]string
			}
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
				t.Error(err)
				http.Error(w, "bad event", 400)
				return
			}
			if event.Path != "/fn/item" || event.RequestContext.ELB.TargetGroupArn != *group.TargetGroupArn ||
				event.HTTPMethod != "POST" || !event.IsBase64Encoded || event.Body != "AP8=" ||
				strings.Join(event.MultiValueHeaders["x-test"], ",") != "A,B" ||
				strings.Join(event.MultiValueQueryStringParameters["q"], ",") != "1,2" {
				t.Errorf("ALB event: %+v", event)
			}
			io.WriteString(w, `{"statusCode":201,"multiValueHeaders":{"set-cookie":["a=1","b=2"]},"body":"hello"}`)
		})
	}
	fn := httpAPIFunction(t, edge, "elb-function")
	mustOK[*elb.ModifyTargetGroupAttributesOutput](t)(client.ModifyTargetGroupAttributes(ctx, &elb.ModifyTargetGroupAttributesInput{
		TargetGroupArn: group.TargetGroupArn, Attributes: []types.TargetGroupAttribute{{Key: aws.String("lambda.multi_value_headers.enabled"), Value: aws.String("true")}},
	}))
	mustOK[*elb.RegisterTargetsOutput](t)(client.RegisterTargets(ctx, &elb.RegisterTargetsInput{TargetGroupArn: group.TargetGroupArn, Targets: []types.TargetDescription{{Id: fn}}}))
	lb := mustOK[*elb.CreateLoadBalancerOutput](t)(client.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{Name: aws.String("lambda-lb")})).LoadBalancers[0]
	listener := mustOK[*elb.CreateListenerOutput](t)(client.CreateListener(ctx, &elb.CreateListenerInput{LoadBalancerArn: lb.LoadBalancerArn, Port: aws.Int32(80), Protocol: "HTTP", DefaultActions: []types.Action{elbFixed("default")}})).Listeners[0]
	mustOK[*elb.CreateRuleOutput](t)(client.CreateRule(ctx, &elb.CreateRuleInput{
		ListenerArn: listener.ListenerArn, Priority: aws.Int32(10),
		Conditions: []types.RuleCondition{
			{Field: aws.String("host-header"), HostHeaderConfig: &types.HostHeaderConditionConfig{Values: []string{"api.example.test"}}},
			{Field: aws.String("path-pattern"), PathPatternConfig: &types.PathPatternConditionConfig{Values: []string{"/fn/*"}}},
		},
		Actions: []types.Action{{Type: "forward", TargetGroupArn: group.TargetGroupArn}},
	}))
	svc := stack.Get[*elbv2.Service](st, elbv2.Name)
	req := mustOK[*http.Request](t)(http.NewRequestWithContext(ctx, "POST", svc.Endpoints()[0].URL+"/fn/item?q=1&q=2", strings.NewReader("\x00\xff")))
	req.Host = "api.example.test.localhost"
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Add("X-Test", "A")
	req.Header.Add("X-Test", "B")
	resp := mustOK[*http.Response](t)(http.DefaultClient.Do(req))
	defer resp.Body.Close()
	body := mustOK[[]byte](t)(io.ReadAll(resp.Body))
	if resp.StatusCode != 201 || string(body) != "hello" || len(resp.Cookies()) != 2 {
		t.Fatalf("ALB returned %d %q %v", resp.StatusCode, body, resp.Header)
	}
}

func TestELBLambdaRequiresServicePermission(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	c := elb.NewFromConfig(e.edge.Config(), func(o *elb.Options) { o.HTTPSignerV4 = e.signer })
	l := lambda.NewFromConfig(e.edge.Config(), func(o *lambda.Options) { o.HTTPSignerV4 = e.signer })
	ctx := t.Context()
	group := mustOK[*elb.CreateTargetGroupOutput](t)(c.CreateTargetGroup(ctx, &elb.CreateTargetGroupInput{Name: aws.String("permission-test"), TargetType: "lambda"})).TargetGroups[0]
	fn := aws.String("arn:aws:lambda:us-east-1:000000000000:function:protected")
	register := func() error {
		_, err := c.RegisterTargets(ctx, &elb.RegisterTargetsInput{TargetGroupArn: group.TargetGroupArn, Targets: []types.TargetDescription{{Id: fn}}})
		return err
	}
	if err := register(); err == nil {
		t.Fatal("registered Lambda target without permission")
	}
	// Create through a signer using the stepped clock.
	mustOK[*lambda.CreateFunctionOutput](t)(l.CreateFunction(ctx, elbFunctionCode(t)))
	if err := register(); err == nil {
		t.Fatal("registered existing function without permission")
	}
	mustOK[*lambda.AddPermissionOutput](t)(l.AddPermission(ctx, &lambda.AddPermissionInput{FunctionName: fn, StatementId: aws.String("ELB"), Action: aws.String("lambda:InvokeFunction"), Principal: aws.String("elasticloadbalancing.amazonaws.com"), SourceArn: group.TargetGroupArn}))
	if err := register(); err != nil {
		t.Fatal(err)
	}
}

func TestELBCognitoHostedLogin(t *testing.T) {
	st, edge, clock := open(t)
	st.SetEndpoint(edge.URL)
	ctx := t.Context()
	ac := acm.NewFromConfig(edge.Config())
	cert := requestELBCert(t, ac, "cognito.example.test")
	c := elb.NewFromConfig(edge.Config())
	idp := cognito.NewFromConfig(edge.Config())
	lb := mustOK[*elb.CreateLoadBalancerOutput](t)(c.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{Name: aws.String("signed-in")})).LoadBalancers[0]
	listener := mustOK[*elb.CreateListenerOutput](t)(c.CreateListener(ctx, &elb.CreateListenerInput{LoadBalancerArn: lb.LoadBalancerArn, Port: aws.Int32(443), Protocol: "HTTPS", Certificates: []types.Certificate{{CertificateArn: cert}}, DefaultActions: []types.Action{elbFixed("default")}})).Listeners[0]
	local := stack.Get[*elbv2.Service](st, elbv2.Name).Endpoints()[0].URL
	pool := mustOK[*cognito.CreateUserPoolOutput](t)(idp.CreateUserPool(ctx, &cognito.CreateUserPoolInput{PoolName: aws.String("members")})).UserPool
	domain := aws.String("elb-members")
	mustOK[*cognito.CreateUserPoolDomainOutput](t)(idp.CreateUserPoolDomain(ctx, &cognito.CreateUserPoolDomainInput{UserPoolId: pool.Id, Domain: domain}))
	poolClient := mustOK[*cognito.CreateUserPoolClientOutput](t)(idp.CreateUserPoolClient(ctx, &cognito.CreateUserPoolClientInput{
		UserPoolId: pool.Id, ClientName: aws.String("alb"), GenerateSecret: true, AllowedOAuthFlowsUserPoolClient: true,
		AllowedOAuthFlows: []cogtypes.OAuthFlowType{"code"}, AllowedOAuthScopes: []string{"openid", "email"},
		CallbackURLs: []string{local + "/oauth2/idpresponse"},
	})).UserPoolClient
	var (
		username = aws.String("member")
		password = aws.String("Passw0rd!")
	)
	mustOK[*cognito.AdminCreateUserOutput](t)(idp.AdminCreateUser(ctx, &cognito.AdminCreateUserInput{
		UserPoolId: pool.Id, Username: username, MessageAction: "SUPPRESS", UserAttributes: []cogtypes.AttributeType{{Name: aws.String("email"), Value: aws.String("member@example.test")}},
	}))
	mustOK[*cognito.AdminSetUserPasswordOutput](t)(idp.AdminSetUserPassword(ctx, &cognito.AdminSetUserPasswordInput{UserPoolId: pool.Id, Username: username, Password: password, Permanent: true}))
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(200)
			return
		}
		segments := strings.Split(r.Header.Get("X-Amzn-Oidc-Data"), ".")
		if len(segments) != 3 {
			http.Error(w, "missing claims", 400)
			return
		}
		if !verifyELBClaims(edge.URL, segments) {
			http.Error(w, "invalid claims signature", 400)
			return
		}
		raw, err := base64.RawURLEncoding.DecodeString(segments[1])
		var claims map[string]any
		if err != nil || json.Unmarshal(raw, &claims) != nil || claims["sub"] != r.Header.Get("X-Amzn-Oidc-Identity") ||
			r.Header.Get("X-Amzn-Oidc-Accesstoken") == "" || claims["email"] != "member@example.test" {
			http.Error(w, "invalid identity", 400)
			return
		}
		fmt.Fprintf(w, "hello %s", claims["email"])
	}))
	defer backend.Close()
	host, portText, err := net.SplitHostPort(strings.TrimPrefix(backend.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port := mustOK[int](t)(strconv.Atoi(portText))
	group := mustOK[*elb.CreateTargetGroupOutput](t)(c.CreateTargetGroup(ctx, &elb.CreateTargetGroupInput{Name: aws.String("protected"), TargetType: "ip", Protocol: "HTTP", Port: aws.Int32(int32(port)), HealthCheckPath: aws.String("/health")})).TargetGroups[0]
	mustOK[*elb.RegisterTargetsOutput](t)(c.RegisterTargets(ctx, &elb.RegisterTargetsInput{TargetGroupArn: group.TargetGroupArn, Targets: []types.TargetDescription{{Id: aws.String(host)}}}))
	mustOK[*elb.ModifyListenerOutput](t)(c.ModifyListener(ctx, &elb.ModifyListenerInput{
		ListenerArn: listener.ListenerArn,
		DefaultActions: []types.Action{
			{Type: "authenticate-cognito", Order: aws.Int32(1), AuthenticateCognitoConfig: &types.AuthenticateCognitoActionConfig{
				UserPoolArn: pool.Arn, UserPoolClientId: poolClient.ClientId, UserPoolDomain: domain, Scope: aws.String("openid email"), SessionTimeout: aws.Int64(5),
			}},
			{Type: "forward", Order: aws.Int32(2), TargetGroupArn: group.TargetGroupArn},
		},
	}))
	st.Tick(ctx)
	jar := mustOK[*cookiejar.Jar](t)(cookiejar.New(nil))
	browser := &http.Client{Jar: jar, Transport: trustedELBTransport(t, ac, cert, "cognito.example.test", clock), Timeout: 5 * time.Second}
	page := mustOK[*http.Response](t)(browser.Get(local + "/account"))
	html := mustOK[[]byte](t)(io.ReadAll(page.Body))
	page.Body.Close()
	if page.StatusCode != 200 || !strings.Contains(string(html), `name="username"`) || !strings.HasPrefix(page.Request.URL.String(), edge.URL+"/"+*pool.Id+"/") {
		t.Fatalf("hosted login = %d %s %s", page.StatusCode, page.Request.URL, html)
	}
	signedIn := mustOK[*http.Response](t)(browser.PostForm(page.Request.URL.String(), url.Values{"username": {*username}, "password": {*password}}))
	body := mustOK[[]byte](t)(io.ReadAll(signedIn.Body))
	signedIn.Body.Close()
	if signedIn.StatusCode != 200 || signedIn.Request.URL.String() != local+"/account" || string(body) != "hello member@example.test" {
		t.Fatalf("after login: %d %s %s", signedIn.StatusCode, signedIn.Request.URL, body)
	}
	u := mustOK[*url.URL](t)(url.Parse(local))
	found := false
	for _, cookie := range jar.Cookies(u) {
		if cookie.Name == "AWSELBAuthSessionCookie" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing ALB session cookie")
	}
	clock.Advance(6 * time.Second)
	browser.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	expired := mustOK[*http.Response](t)(browser.Get(local + "/account"))
	expired.Body.Close()
	if expired.StatusCode != 302 {
		t.Fatalf("after session expiration: %d", expired.StatusCode)
	}
}

func elbFunctionCode(t *testing.T) *lambda.CreateFunctionInput {
	t.Helper()
	var code bytes.Buffer
	z := zip.NewWriter(&code)
	mustOK[io.Writer](t)(z.Create("handler.py"))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return &lambda.CreateFunctionInput{
		FunctionName: aws.String("protected"), Role: aws.String("arn:aws:iam::000000000000:role/elb-function"),
		Runtime: lambdatypes.RuntimePython313, Handler: aws.String("handler.handler"),
		Code: &lambdatypes.FunctionCode{ZipFile: code.Bytes()},
	}
}

func TestELBOIDC(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	ac := acm.NewFromConfig(edge.Config())
	cert := requestELBCert(t, ac, "oidc.example.test")
	c := elb.NewFromConfig(edge.Config())
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/authorize":
			q := r.URL.Query()
			if q.Get("client_id") != "app" || q.Get("prompt") != "login" || q.Get("response_type") != "code" {
				t.Errorf("authorization query: %v", q)
				w.WriteHeader(400)
				return
			}
			callback, err := url.Parse(q.Get("redirect_uri"))
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			callback.RawQuery = url.Values{"code": {"test-code"}, "state": {q.Get("state")}}.Encode()
			http.Redirect(w, r, callback.String(), 302)
		case "/token":
			user, password, ok := r.BasicAuth()
			if !ok || user != "app" || password != "local-secret" || r.FormValue("code") != "test-code" {
				t.Error("invalid token request")
				w.WriteHeader(400)
				return
			}
			io.WriteString(w, `{"access_token":"test-token","expires_in":30}`)
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer test-token" {
				t.Error("invalid user-info request")
				w.WriteHeader(401)
				return
			}
			io.WriteString(w, `{"sub":"local-user"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	lb := mustOK[*elb.CreateLoadBalancerOutput](t)(c.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{Name: aws.String("oidc")})).LoadBalancers[0]
	config := &types.AuthenticateOidcActionConfig{
		Issuer: aws.String(provider.URL), AuthorizationEndpoint: aws.String(provider.URL + "/authorize"),
		TokenEndpoint: aws.String(provider.URL + "/token"), UserInfoEndpoint: aws.String(provider.URL + "/userinfo"),
		ClientId: aws.String("app"), ClientSecret: aws.String("local-secret"), AuthenticationRequestExtraParams: map[string]string{"prompt": "login"},
	}
	last := elbFixed("authenticated")
	last.Order = aws.Int32(2)
	actions := []types.Action{{Type: "authenticate-oidc", Order: aws.Int32(1), AuthenticateOidcConfig: config}, last}
	listener := mustOK[*elb.CreateListenerOutput](t)(c.CreateListener(ctx, &elb.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Port: aws.Int32(443), Protocol: "HTTPS", Certificates: []types.Certificate{{CertificateArn: cert}}, DefaultActions: actions,
	})).Listeners[0]
	if got := listener.DefaultActions[0].AuthenticateOidcConfig; got.ClientSecret != nil || got.AuthenticationRequestExtraParams["prompt"] != "login" {
		t.Fatalf("OIDC response = %+v", got)
	}
	config.ClientSecret = nil
	config.UseExistingClientSecret = aws.Bool(true)
	mustOK[*elb.ModifyListenerOutput](t)(c.ModifyListener(ctx, &elb.ModifyListenerInput{ListenerArn: listener.ListenerArn, DefaultActions: actions}))
	local := stack.Get[*elbv2.Service](st, elbv2.Name).Endpoints()[0].URL
	jar := mustOK[*cookiejar.Jar](t)(cookiejar.New(nil))
	browser := &http.Client{Jar: jar, Transport: trustedELBTransport(t, ac, cert, "oidc.example.test", clock), Timeout: 5 * time.Second}
	resp := mustOK[*http.Response](t)(browser.Get(local + "/private"))
	defer resp.Body.Close()
	body := mustOK[[]byte](t)(io.ReadAll(resp.Body))
	if resp.StatusCode != 200 || string(body) != "authenticated" {
		t.Fatalf("OIDC returned %d: %s", resp.StatusCode, body)
	}
}

func verifyELBClaims(edgeURL string, segments []string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(segments[0])
	var header struct{ Kid string }
	if err != nil || json.Unmarshal(raw, &header) != nil || header.Kid == "" {
		return false
	}
	response, err := http.Get(edgeURL + elbv2.AuthKeysPath + header.Kid)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	key, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != 200 {
		return false
	}
	block, _ := pem.Decode(key)
	if block == nil {
		return false
	}
	decoded, err := x509.ParsePKIXPublicKey(block.Bytes)
	public, ok := decoded.(*ecdsa.PublicKey)
	if err != nil || !ok {
		return false
	}
	signature, err := base64.RawURLEncoding.DecodeString(segments[2])
	if err != nil || len(signature) != 64 {
		return false
	}
	hash := sha256.Sum256([]byte(segments[0] + "." + segments[1]))
	return ecdsa.Verify(public, hash[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:]))
}
