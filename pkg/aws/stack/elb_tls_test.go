package stack_test

import (
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	acm "github.com/aws/aws-sdk-go-v2/service/acm"
	acmtypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	route53 "github.com/aws/aws-sdk-go-v2/service/route53"
	dnstypes "github.com/aws/aws-sdk-go-v2/service/route53/types"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"

	localacm "github.com/6cclab/stackyard/pkg/aws/acm"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/elbv2"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func requestELBCert(t *testing.T, c *acm.Client, domain string) *string {
	t.Helper()
	return mustOK[*acm.RequestCertificateOutput](t)(c.RequestCertificate(t.Context(), &acm.RequestCertificateInput{
		DomainName: aws.String(domain), ValidationMethod: acmtypes.ValidationMethodEmail,
	})).CertificateArn
}

func trustedELBTransport(t *testing.T, c *acm.Client, arn *string, domain string, clock *awstest.Clock) *http.Transport {
	t.Helper()
	cert := mustOK[*acm.GetCertificateOutput](t)(c.GetCertificate(t.Context(), &acm.GetCertificateInput{CertificateArn: arn}))
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(aws.ToString(cert.CertificateChain))) {
		t.Fatal("invalid local CA certificate")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: domain, Time: clock.Now}}
	t.Cleanup(transport.CloseIdleConnections)
	return transport
}

func TestELBACMDNSAndSNI(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	cfg := edge.Config()
	ac := acm.NewFromConfig(cfg)
	dns := route53.NewFromConfig(cfg)
	c := elb.NewFromConfig(cfg)
	const domain = "test.example"
	fallback := requestELBCert(t, ac, "default."+domain)
	alternate := mustOK[*acm.RequestCertificateOutput](t)(ac.RequestCertificate(ctx, &acm.RequestCertificateInput{
		DomainName: aws.String(domain), ValidationMethod: "DNS",
	})).CertificateArn
	describe := func() *acmtypes.CertificateDetail {
		return mustOK[*acm.DescribeCertificateOutput](t)(ac.DescribeCertificate(ctx, &acm.DescribeCertificateInput{CertificateArn: alternate})).Certificate
	}
	cert := describe()
	if cert.Status != acmtypes.CertificateStatusPendingValidation || len(cert.DomainValidationOptions) != 1 {
		t.Fatalf("pending certificate = %+v", cert)
	}
	rr := cert.DomainValidationOptions[0].ResourceRecord
	zone := mustOK[*route53.CreateHostedZoneOutput](t)(dns.CreateHostedZone(ctx, &route53.CreateHostedZoneInput{
		Name: aws.String(domain), CallerReference: aws.String("acm-sni"),
	})).HostedZone
	mustOK[*route53.ChangeResourceRecordSetsOutput](t)(dns.ChangeResourceRecordSets(ctx, &route53.ChangeResourceRecordSetsInput{
		HostedZoneId: zone.Id, ChangeBatch: &dnstypes.ChangeBatch{Changes: []dnstypes.Change{{
			Action: dnstypes.ChangeActionCreate,
			ResourceRecordSet: &dnstypes.ResourceRecordSet{Name: rr.Name, Type: dnstypes.RRTypeCname, TTL: aws.Int64(60),
				ResourceRecords: []dnstypes.ResourceRecord{{Value: rr.Value}}},
		}}},
	}))
	clock.Advance(time.Second)
	st.Tick(ctx)
	if cert = describe(); cert.Status != acmtypes.CertificateStatusIssued {
		t.Fatalf("certificate status %s", cert.Status)
	}

	lb := mustOK[*elb.CreateLoadBalancerOutput](t)(c.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{Name: aws.String("acm-sni")})).LoadBalancers[0]
	l := mustOK[*elb.CreateListenerOutput](t)(c.CreateListener(ctx, &elb.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Port: aws.Int32(443), Protocol: "HTTPS", SslPolicy: aws.String("ELBSecurityPolicy-TLS13-1-2-2021-06"),
		Certificates: []elbtypes.Certificate{{CertificateArn: fallback}}, DefaultActions: []elbtypes.Action{elbFixed("TLS")},
	})).Listeners[0]
	mustOK[*elb.AddListenerCertificatesOutput](t)(c.AddListenerCertificates(ctx, &elb.AddListenerCertificatesInput{
		ListenerArn: l.ListenerArn, Certificates: []elbtypes.Certificate{{CertificateArn: alternate}},
	}))
	if _, err := ac.DeleteCertificate(ctx, &acm.DeleteCertificateInput{CertificateArn: alternate}); err == nil {
		t.Fatal("deleted a certificate in use")
	}
	url := stack.Get[*elbv2.Service](st, elbv2.Name).Endpoints()[0].URL
	for _, host := range []string{domain, "default." + domain} {
		client := &http.Client{Transport: trustedELBTransport(t, ac, fallback, host, clock)}
		response := mustOK[*http.Response](t)(client.Get(url))
		response.Body.Close()
		if response.StatusCode != 200 || response.TLS.PeerCertificates[0].Subject.CommonName != host {
			t.Fatalf("request for %s selected %s and returned %d", host, response.TLS.PeerCertificates[0].Subject.CommonName, response.StatusCode)
		}
	}
}

func TestELBAccessLogDelivery(t *testing.T) {
	clock := awstest.NewClock()
	st, edge := openELBStack(t, clock, nil, "enforce")
	ctx := t.Context()
	c := elb.NewFromConfig(edge.Config())
	bucket := aws.String("access-log-test")
	objects := s3.NewFromConfig(edge.Config(), func(opts *s3.Options) { opts.UsePathStyle = true })
	mustOK[*s3.CreateBucketOutput](t)(objects.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	lb := mustOK[*elb.CreateLoadBalancerOutput](t)(c.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{Name: aws.String("access-log-test")})).LoadBalancers[0]
	mustOK[*elb.ModifyLoadBalancerAttributesOutput](t)(c.ModifyLoadBalancerAttributes(ctx, &elb.ModifyLoadBalancerAttributesInput{
		LoadBalancerArn: lb.LoadBalancerArn, Attributes: []elbtypes.LoadBalancerAttribute{
			{Key: aws.String("access_logs.s3.enabled"), Value: aws.String("true")},
			{Key: aws.String("access_logs.s3.bucket"), Value: bucket},
			{Key: aws.String("access_logs.s3.prefix"), Value: aws.String("prefix")},
		},
	}))
	mustOK[*elb.CreateListenerOutput](t)(c.CreateListener(ctx, &elb.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Port: aws.Int32(80), Protocol: "HTTP", DefaultActions: []elbtypes.Action{elbFixed("logged")},
	}))
	url := stack.Get[*elbv2.Service](st, elbv2.Name).Endpoints()[0].URL
	resp := mustOK[*http.Response](t)(http.Get(url + "/logged"))
	mustOK[[]byte](t)(io.ReadAll(resp.Body))
	resp.Body.Close()
	contents := func() []*string {
		list := mustOK[*s3.ListObjectsV2Output](t)(objects.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket}))
		var keys []*string
		for _, object := range list.Contents {
			keys = append(keys, object.Key)
		}
		return keys
	}
	clock.Advance(5 * time.Minute)
	st.Tick(ctx)
	if len(contents()) != 0 {
		t.Fatal("log delivery bypassed the bucket policy")
	}
	mustOK[*s3.PutBucketPolicyOutput](t)(objects.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: bucket, Policy: aws.String(
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"logdelivery.elasticloadbalancing.amazonaws.com"},"Action":"s3:PutObject","Resource":"arn:aws:s3:::access-log-test/prefix/AWSLogs/000000000000/*"}]}`,
	)}))
	clock.Advance(time.Second)
	st.Tick(ctx)
	keys := contents()
	if len(keys) != 1 {
		t.Fatalf("log objects %v", keys)
	}
	if !strings.HasPrefix(aws.ToString(keys[0]), "prefix/AWSLogs/000000000000/elasticloadbalancing/"+awslocal.DefaultRegion+"/2026/12/04/") {
		t.Fatalf("log key %s", aws.ToString(keys[0]))
	}
	object := mustOK[*s3.GetObjectOutput](t)(objects.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: keys[0]}))
	defer object.Body.Close()
	unzip := mustOK[*gzip.Reader](t)(gzip.NewReader(object.Body))
	defer unzip.Close()
	line := string(mustOK[[]byte](t)(io.ReadAll(unzip)))
	if !strings.Contains(line, "/logged HTTP/1.1") || !strings.Contains(line, `"fixed-response"`) {
		t.Fatalf("log entry %s", line)
	}
}

func openELBStack(t *testing.T, clock *awstest.Clock, runtime containers.Runtime, enforcement string) (*stack.Stack, *awstest.Stack) {
	t.Helper()
	if runtime == nil {
		runtime = containerstest.New()
	}
	cfg := &awslocal.Config{Listen: "127.0.0.1", StateDir: t.TempDir(), DefaultRegion: awslocal.DefaultRegion, IAMEnforcement: enforcement}
	st := mustOK[*stack.Stack](t)(stack.Open(cfg, stack.Options{Now: clock.Now, Runtime: runtime}))
	t.Cleanup(func() { st.Close() })
	server := httptest.NewServer(st.Edge)
	t.Cleanup(server.Close)
	st.SetEndpoint(server.URL)
	return st, &awstest.Stack{URL: server.URL, StateDir: cfg.StateDir, Edge: st.Edge, Creds: st.Creds}
}

func TestELBNLBTLSTermination(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	ac := acm.NewFromConfig(edge.Config())
	c := elb.NewFromConfig(edge.Config())
	cert := requestELBCert(t, ac, "network.example.test")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			t.Error("NLB sent TLS to a TCP target")
		}
		io.WriteString(w, "tcp backend")
	}))
	defer backend.Close()
	host, port := mustAddress(t, backend.URL)
	group := mustOK[*elb.CreateTargetGroupOutput](t)(c.CreateTargetGroup(ctx, &elb.CreateTargetGroupInput{
		Name: aws.String("network-tls"), TargetType: "ip", Protocol: "TCP", Port: aws.Int32(port),
	})).TargetGroups[0].TargetGroupArn
	mustOK[*elb.RegisterTargetsOutput](t)(c.RegisterTargets(ctx, &elb.RegisterTargetsInput{
		TargetGroupArn: group, Targets: []elbtypes.TargetDescription{{Id: aws.String(host)}},
	}))
	lb := mustOK[*elb.CreateLoadBalancerOutput](t)(c.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{
		Name: aws.String("network-tls"), Type: "network",
	})).LoadBalancers[0]
	mustOK[*elb.CreateListenerOutput](t)(c.CreateListener(ctx, &elb.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Port: aws.Int32(443), Protocol: "TLS", Certificates: []elbtypes.Certificate{{CertificateArn: cert}},
		DefaultActions: []elbtypes.Action{{Type: "forward", TargetGroupArn: group}},
	}))
	st.Tick(ctx)
	endpoint := stack.Get[*elbv2.Service](st, elbv2.Name).Endpoints()[0].URL
	client := &http.Client{Transport: trustedELBTransport(t, ac, cert, "network.example.test", clock), Timeout: 5 * time.Second}
	res := mustOK[*http.Response](t)(client.Get("https:" + strings.TrimPrefix(endpoint, "tls:")))
	defer res.Body.Close()
	if body := mustOK[[]byte](t)(io.ReadAll(res.Body)); string(body) != "tcp backend" || res.StatusCode != 200 {
		t.Fatalf("TLS listener returned %d %s", res.StatusCode, body)
	}
}

func mustAddress(t *testing.T, addr string) (string, int32) {
	t.Helper()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(addr, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	n := mustOK[int](t)(strconv.Atoi(port))
	return host, int32(n)
}

func TestELBMutualTLS(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	cfg := edge.Config()
	ac := acm.NewFromConfig(cfg)
	c := elb.NewFromConfig(cfg)
	s := s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })
	caKey := mustOK[*ecdsa.PrivateKey](t)(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "client CA"},
		NotBefore: clock.Now().Add(-time.Minute), NotAfter: clock.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	ca := mustOK[[]byte](t)(x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey))
	clientKey := mustOK[*ecdsa.PrivateKey](t)(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	clientTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: tmpl.NotBefore, NotAfter: tmpl.NotAfter,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature,
	}
	leaf := mustOK[[]byte](t)(x509.CreateCertificate(rand.Reader, clientTemplate, tmpl, &clientKey.PublicKey, caKey))
	bundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca})
	bucket, key := aws.String("client-trust-store"), aws.String("ca.pem")
	mustOK[*s3.CreateBucketOutput](t)(s.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	mustOK[*s3.PutObjectOutput](t)(s.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key, Body: bytes.NewReader(bundle)}))
	trust := mustOK[*elb.CreateTrustStoreOutput](t)(c.CreateTrustStore(ctx, &elb.CreateTrustStoreInput{
		Name: aws.String("client-ca"), CaCertificatesBundleS3Bucket: bucket, CaCertificatesBundleS3Key: key,
	})).TrustStores[0]
	const domain = "mutual.example.test"
	cert := requestELBCert(t, ac, domain)
	lb := mustOK[*elb.CreateLoadBalancerOutput](t)(c.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{Name: aws.String("mutual-tls")})).LoadBalancers[0]
	mustOK[*elb.CreateListenerOutput](t)(c.CreateListener(ctx, &elb.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancerArn, Port: aws.Int32(443), Protocol: "HTTPS",
		Certificates: []elbtypes.Certificate{{CertificateArn: cert}}, DefaultActions: []elbtypes.Action{elbFixed("authenticated")},
		MutualAuthentication: &elbtypes.MutualAuthenticationAttributes{Mode: aws.String("verify"), TrustStoreArn: trust.TrustStoreArn},
	}))
	endpoint := stack.Get[*elbv2.Service](st, elbv2.Name).Endpoints()[0].URL
	client := &http.Client{Transport: trustedELBTransport(t, ac, cert, domain, clock), Timeout: 5 * time.Second}
	if response, err := client.Get(endpoint); err == nil {
		response.Body.Close()
		t.Fatal("mutual TLS accepted a request without a client certificate")
	}
	verify := trustedELBTransport(t, ac, cert, domain, clock)
	verify.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{leaf}, PrivateKey: clientKey}}
	client.Transport = verify
	res := mustOK[*http.Response](t)(client.Get(endpoint))
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("mutual TLS request returned %d", res.StatusCode)
	}
}

func TestACMCloudFormationDNS(t *testing.T) {
	st, edge, _ := open(t)
	ctx := t.Context()
	cfg := edge.Config()
	dns := route53.NewFromConfig(cfg)
	zone := mustOK[*route53.CreateHostedZoneOutput](t)(dns.CreateHostedZone(ctx, &route53.CreateHostedZoneInput{
		Name: aws.String("cfn.example.test"), CallerReference: aws.String("cfn-cert"),
	})).HostedZone
	body := fmt.Sprintf(`Resources:
  Certificate:
    Type: AWS::CertificateManager::Certificate
    Properties:
      DomainName: cfn.example.test
      ValidationMethod: DNS
      DomainValidationOptions:
        - DomainName: cfn.example.test
          HostedZoneId: %s
      Tags:
        - Key: CreatedBy
          Value: CloudFormation
`, aws.ToString(zone.Id))
	client := cfn.NewFromConfig(cfg)
	out := mustOK[*cfn.CreateStackOutput](t)(client.CreateStack(ctx, &cfn.CreateStackInput{
		StackName: aws.String("acm-dns"), TemplateBody: &body,
	}))
	checkStack(t, st, client, *out.StackId, "CREATE_COMPLETE", "")
	resource := mustOK[*cfn.DescribeStackResourceOutput](t)(client.DescribeStackResource(ctx, &cfn.DescribeStackResourceInput{
		StackName: out.StackId, LogicalResourceId: aws.String("Certificate"),
	})).StackResourceDetail
	ac := acm.NewFromConfig(cfg)
	cert := mustOK[*acm.DescribeCertificateOutput](t)(ac.DescribeCertificate(ctx, &acm.DescribeCertificateInput{
		CertificateArn: resource.PhysicalResourceId,
	})).Certificate
	if cert.Status != "ISSUED" {
		t.Fatalf("certificate is %s", cert.Status)
	}
}

func TestACMImportListTagsAndRenew(t *testing.T) {
	st, edge, clock := open(t)
	ctx := t.Context()
	client := acm.NewFromConfig(edge.Config())
	issued := mustOK[*acm.RequestCertificateOutput](t)(client.RequestCertificate(ctx, &acm.RequestCertificateInput{
		DomainName: aws.String("issued.example.test"), ValidationMethod: "EMAIL", KeyAlgorithm: "EC_prime256v1",
	})).CertificateArn
	read := func(arn *string) *acm.GetCertificateOutput {
		t.Helper()
		return mustOK[*acm.GetCertificateOutput](t)(client.GetCertificate(ctx, &acm.GetCertificateInput{CertificateArn: arn}))
	}
	before := read(issued)
	pair := mustOK[*tls.Certificate](t)(stack.Get[*localacm.Service](st, "acm").Certificate(
		protocol.Caller{Account: awslocal.DefaultAccount, Region: awslocal.DefaultRegion}, *issued))
	private := mustOK[[]byte](t)(x509.MarshalPKCS8PrivateKey(pair.PrivateKey))
	imported := mustOK[*acm.ImportCertificateOutput](t)(client.ImportCertificate(ctx, &acm.ImportCertificateInput{
		Certificate: []byte(*before.Certificate), CertificateChain: []byte(*before.CertificateChain),
		PrivateKey: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}),
	})).CertificateArn
	mustOK[*acm.AddTagsToCertificateOutput](t)(client.AddTagsToCertificate(ctx, &acm.AddTagsToCertificateInput{
		CertificateArn: imported, Tags: []acmtypes.Tag{{Key: aws.String("stage"), Value: aws.String("test")}},
	}))
	tags := mustOK[*acm.ListTagsForCertificateOutput](t)(client.ListTagsForCertificate(ctx, &acm.ListTagsForCertificateInput{CertificateArn: imported})).Tags
	if len(tags) != 1 || aws.ToString(tags[0].Value) != "test" {
		t.Fatalf("tags = %+v", tags)
	}
	mustOK[*acm.RemoveTagsFromCertificateOutput](t)(client.RemoveTagsFromCertificate(ctx, &acm.RemoveTagsFromCertificateInput{
		CertificateArn: imported, Tags: []acmtypes.Tag{{Key: aws.String("stage")}},
	}))
	list := mustOK[*acm.ListCertificatesOutput](t)(client.ListCertificates(ctx, &acm.ListCertificatesInput{
		CertificateStatuses: []acmtypes.CertificateStatus{"ISSUED"}, MaxItems: aws.Int32(1),
		Includes: &acmtypes.Filters{KeyTypes: []acmtypes.KeyAlgorithm{"EC_prime256v1"}, ExtendedKeyUsage: []acmtypes.ExtendedKeyUsageName{"TLS_WEB_SERVER_AUTHENTICATION"}},
	}))
	if len(list.CertificateSummaryList) != 1 || list.NextToken == nil {
		t.Fatalf("first certificate page = %+v", list)
	}
	next := mustOK[*acm.ListCertificatesOutput](t)(client.ListCertificates(ctx, &acm.ListCertificatesInput{
		Includes: &acmtypes.Filters{KeyTypes: []acmtypes.KeyAlgorithm{"EC_prime256v1"}}, NextToken: list.NextToken,
	}))
	if len(next.CertificateSummaryList) != 1 || aws.ToString(next.CertificateSummaryList[0].CertificateArn) == aws.ToString(list.CertificateSummaryList[0].CertificateArn) {
		t.Fatalf("second certificate page = %+v", next)
	}
	clock.Advance(time.Hour)
	mustOK[*acm.RenewCertificateOutput](t)(client.RenewCertificate(ctx, &acm.RenewCertificateInput{CertificateArn: issued}))
	if after := read(issued); aws.ToString(after.Certificate) == aws.ToString(before.Certificate) || aws.ToString(after.CertificateChain) != aws.ToString(before.CertificateChain) {
		t.Fatal("renewal did not issue a new certificate from the existing CA")
	}
	mustOK[*acm.DeleteCertificateOutput](t)(client.DeleteCertificate(ctx, &acm.DeleteCertificateInput{CertificateArn: imported}))
}
