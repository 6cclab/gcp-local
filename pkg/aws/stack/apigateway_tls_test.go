package stack_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	acm "github.com/aws/aws-sdk-go-v2/service/acm"
	acmtypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	apigwtypes "github.com/aws/aws-sdk-go-v2/service/apigateway/types"
	gw "github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	gwtypes "github.com/aws/aws-sdk-go-v2/service/apigatewayv2/types"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
)

// importUnrelatedCertificate imports into ACM a certificate for domain that no
// aws-local CA signed, and returns its ARN.
func importUnrelatedCertificate(t *testing.T, c *acm.Client, domain string) *string {
	t.Helper()
	key := mustOK[*ecdsa.PrivateKey](t)(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	template := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: domain}, DNSNames: []string{domain},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der := mustOK[[]byte](t)(x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key))
	private := mustOK[[]byte](t)(x509.MarshalPKCS8PrivateKey(key))
	return mustOK[*acm.ImportCertificateOutput](t)(c.ImportCertificate(t.Context(), &acm.ImportCertificateInput{
		Certificate: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		PrivateKey:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}),
	})).CertificateArn
}

func TestHTTPAPIVPCLinkVerifiesHTTPSListeners(t *testing.T) {
	const domain = "secure.example.test"
	st, edge, clock := open(t)
	st.SetEndpoint(edge.URL)
	ctx := t.Context()
	ac := acm.NewFromConfig(edge.Config())
	c := elb.NewFromConfig(edge.Config())
	host, port := vpcBackend(t, "tls-backend")

	balancer := mustOK[*elb.CreateLoadBalancerOutput](t)(c.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{Name: aws.String("secure")})).LoadBalancers[0]
	group := mustOK[*elb.CreateTargetGroupOutput](t)(c.CreateTargetGroup(ctx, &elb.CreateTargetGroupInput{Name: aws.String("secure"), TargetType: "ip", Protocol: "HTTP", Port: aws.Int32(int32(port))})).TargetGroups[0]
	mustOK[*elb.RegisterTargetsOutput](t)(c.RegisterTargets(ctx, &elb.RegisterTargetsInput{TargetGroupArn: group.TargetGroupArn, Targets: []elbtypes.TargetDescription{{Id: aws.String(host)}}}))
	listener := func(certificate *string, listenerPort int32) *string {
		return mustOK[*elb.CreateListenerOutput](t)(c.CreateListener(ctx, &elb.CreateListenerInput{LoadBalancerArn: balancer.LoadBalancerArn, Port: aws.Int32(listenerPort), Protocol: "HTTPS",
			Certificates:   []elbtypes.Certificate{{CertificateArn: certificate}},
			DefaultActions: []elbtypes.Action{{Type: "forward", TargetGroupArn: group.TargetGroupArn}}})).Listeners[0].ListenerArn
	}
	issued := listener(mustOK[*acm.RequestCertificateOutput](t)(ac.RequestCertificate(ctx, &acm.RequestCertificateInput{DomainName: aws.String(domain), ValidationMethod: acmtypes.ValidationMethodEmail})).CertificateArn, 443)
	// A certificate that no aws-local CA signed, for the same name.
	unrelated := listener(importUnrelatedCertificate(t, ac, domain), 8443)
	clock.Advance(time.Second)
	st.Tick(ctx)

	g := gw.NewFromConfig(edge.Config())
	link := mustOK[*gw.CreateVpcLinkOutput](t)(g.CreateVpcLink(ctx, &gw.CreateVpcLinkInput{Name: aws.String("secure"), SubnetIds: []string{"subnet-1"}}))
	api := mustOK[*gw.CreateApiOutput](t)(g.CreateApi(ctx, &gw.CreateApiInput{Name: aws.String("secure"), ProtocolType: gwtypes.ProtocolTypeHttp}))
	route := func(key string, listenerARN *string) {
		integration := mustOK[*gw.CreateIntegrationOutput](t)(g.CreateIntegration(ctx, &gw.CreateIntegrationInput{ApiId: api.ApiId, IntegrationType: gwtypes.IntegrationTypeHttpProxy,
			IntegrationMethod: aws.String("ANY"), IntegrationUri: listenerARN, ConnectionType: gwtypes.ConnectionTypeVpcLink, ConnectionId: link.VpcLinkId,
			PayloadFormatVersion: aws.String("1.0"), TlsConfig: &gwtypes.TlsConfigInput{ServerNameToVerify: aws.String(domain)}}))
		mustOK[*gw.CreateRouteOutput](t)(g.CreateRoute(ctx, &gw.CreateRouteInput{ApiId: api.ApiId, RouteKey: aws.String(key), Target: aws.String("integrations/" + aws.ToString(integration.IntegrationId))}))
	}
	route("GET /issued", issued)
	route("GET /unrelated", unrelated)
	mustOK[*gw.CreateStageOutput](t)(g.CreateStage(ctx, &gw.CreateStageInput{ApiId: api.ApiId, StageName: aws.String("$default"), AutoDeploy: aws.Bool(true)}))
	base := edge.URL + "/_aws-local/execute-api/" + aws.ToString(api.ApiId)

	if status, body := get(t, base+"/issued", ""); status != 200 || !strings.HasPrefix(body, "tls-backend ") {
		t.Errorf("an ACM-issued certificate = %d %q", status, body)
	}
	if status, body := get(t, base+"/unrelated", ""); status != 500 {
		t.Errorf("a certificate from an unrelated CA = %d %q", status, body)
	}
}

func TestRESTInsecureSkipVerification(t *testing.T) {
	_, edge, _ := open(t)
	ctx := t.Context()
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("over TLS")) }))
	t.Cleanup(backend.Close)

	c := apigw.NewFromConfig(edge.Config())
	api := mustOK[*apigw.CreateRestApiOutput](t)(c.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("tls")}))
	integrate := func(part string, insecure bool) {
		res := mustOK[*apigw.CreateResourceOutput](t)(c.CreateResource(ctx, &apigw.CreateResourceInput{RestApiId: api.Id, ParentId: api.RootResourceId, PathPart: aws.String(part)}))
		mustOK[*apigw.PutMethodOutput](t)(c.PutMethod(ctx, &apigw.PutMethodInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: aws.String("GET"), AuthorizationType: aws.String("NONE")}))
		mustOK[*apigw.PutIntegrationOutput](t)(c.PutIntegration(ctx, &apigw.PutIntegrationInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: aws.String("GET"), Type: apigwtypes.IntegrationTypeHttpProxy,
			IntegrationHttpMethod: aws.String("GET"), Uri: aws.String(backend.URL), TlsConfig: &apigwtypes.TlsConfig{InsecureSkipVerification: insecure}}))
	}
	integrate("skip", true)
	integrate("verify", false)
	mustOK[*apigw.CreateDeploymentOutput](t)(c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: api.Id, StageName: aws.String("prod")}))
	base := edge.URL + "/_aws-local/execute-api/" + aws.ToString(api.Id) + "/prod"

	if status, body := get(t, base+"/skip", ""); status != 200 || body != "over TLS" {
		t.Errorf("insecureSkipVerification = %d %q", status, body)
	}
	if status, body := get(t, base+"/verify", ""); status < 500 {
		t.Errorf("without it = %d %q", status, body)
	}
}
