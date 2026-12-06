package stack_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2 "github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	s3controltypes "github.com/aws/aws-sdk-go-v2/service/s3control/types"
	sqs "github.com/aws/aws-sdk-go-v2/service/sqs"
)

func (e iamTest) ec2(cfg aws.Config) *ec2.Client {
	return ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.HTTPSignerV4 = e.signer })
}

// through sends a client's requests to a VPC endpoint's own name, which the
// edge reads as a request through that endpoint. The name is signed; the
// connection goes to the local edge.
func (e iamTest) through(t *testing.T, cfg aws.Config, service, endpoint string) aws.Config {
	t.Helper()
	local := mustOK[*url.URL](t)(url.Parse(e.edge.URL))
	name := fmt.Sprintf("%s.%s.us-east-1.vpce.localhost:%s", endpoint, service, local.Port())
	cfg.BaseEndpoint = aws.String("http://" + name)
	cfg.HTTPClient = httpClientFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != name && !strings.HasSuffix(r.URL.Host, "."+name) {
			return nil, fmt.Errorf("unexpected endpoint host: %s", r.URL.Host)
		}
		r = r.Clone(r.Context())
		r.Host, r.URL.Host = r.URL.Host, local.Host
		return http.DefaultClient.Do(r)
	})
	return cfg
}

func (e iamTest) vpc(t *testing.T, cidr string) string {
	t.Helper()
	return aws.ToString(mustOK[*ec2.CreateVpcOutput](t)(e.ec2(e.edge.Config()).CreateVpc(t.Context(), &ec2.CreateVpcInput{CidrBlock: aws.String(cidr)})).Vpc.VpcId)
}

func (e iamTest) vpcEndpoint(t *testing.T, vpc, service, policy string) string {
	t.Helper()
	in := &ec2.CreateVpcEndpointInput{VpcId: aws.String(vpc), ServiceName: aws.String("com.amazonaws.us-east-1." + service), VpcEndpointType: ec2types.VpcEndpointTypeInterface}
	if policy != "" {
		in.PolicyDocument = aws.String(policy)
	}
	return aws.ToString(mustOK[*ec2.CreateVpcEndpointOutput](t)(e.ec2(e.edge.Config()).CreateVpcEndpoint(t.Context(), in)).VpcEndpoint.VpcEndpointId)
}

// A request to a VPC endpoint's name carries aws:SourceVpce and aws:SourceVpc,
// and the endpoint's policy limits what it can do, whatever the caller's own
// policies allow. Changing the endpoint's policy takes effect on the next call.
func TestVPCEndpointPolicyAndSourceKeys(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	vpc := e.vpc(t, "10.0.0.0/16")
	sendOnly := `{"Statement":{"Effect":"Allow","Principal":"*","Action":["sqs:SendMessage","sqs:GetQueueUrl"],"Resource":"*"}}`
	endpoint := e.vpcEndpoint(t, vpc, "sqs", sendOnly)

	queueURL := mustOK[*sqs.CreateQueueOutput](t)(e.sqs(e.edge.Config()).CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("jobs")})).QueueUrl
	_, cfg := e.user(t, fmt.Sprintf(`{"Statement":[
		{"Effect":"Allow","Action":"sqs:*","Resource":"*"},
		{"Effect":"Deny","Action":"sqs:PurgeQueue","Resource":"*","Condition":{"StringNotEquals":{"aws:SourceVpce":%q}}}]}`, endpoint))
	direct := e.sqs(cfg)
	inside := e.sqs(e.through(t, cfg, "sqs", endpoint))

	mustOK[*sqs.ReceiveMessageOutput](t)(direct.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: queueURL}))
	mustOK[*sqs.SendMessageOutput](t)(inside.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: queueURL, MessageBody: aws.String("hello")}))
	_, err := inside.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: queueURL})
	wantAPI(t, err, "AccessDenied", fmt.Sprintf("User: %s is not authorized to perform: sqs:ReceiveMessage on resource: arn:aws:sqs:us-east-1:000000000000:jobs because no VPC endpoint policy allows the sqs:ReceiveMessage action",
		"arn:aws:iam::000000000000:user/alice"))

	// aws:SourceVpce: the user's deny holds outside the endpoint only.
	_, err = direct.PurgeQueue(ctx, &sqs.PurgeQueueInput{QueueUrl: queueURL})
	wantAPI(t, err, "AccessDenied", "")

	// An explicit deny in the endpoint policy, then the default policy again.
	ec2api := e.ec2(e.edge.Config())
	denyAll := `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"},{"Effect":"Deny","Principal":"*","Action":"sqs:SendMessage","Resource":"*"}]}`
	mustOK[*ec2.ModifyVpcEndpointOutput](t)(ec2api.ModifyVpcEndpoint(ctx, &ec2.ModifyVpcEndpointInput{VpcEndpointId: aws.String(endpoint), PolicyDocument: aws.String(denyAll)}))
	_, err = inside.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: queueURL, MessageBody: aws.String("again")})
	wantAPI(t, err, "AccessDenied", "")
	if _, err := inside.PurgeQueue(ctx, &sqs.PurgeQueueInput{QueueUrl: queueURL}); err != nil {
		t.Fatalf("PurgeQueue through the endpoint: %v", err)
	}
	mustOK[*ec2.ModifyVpcEndpointOutput](t)(ec2api.ModifyVpcEndpoint(ctx, &ec2.ModifyVpcEndpointInput{VpcEndpointId: aws.String(endpoint), ResetPolicy: aws.Bool(true)}))
	mustOK[*sqs.SendMessageOutput](t)(inside.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: queueURL, MessageBody: aws.String("again")}))
}

// An access point with a VPC configuration answers only through a VPC endpoint
// in that VPC.
func TestS3VPCAccessPointOnlyThroughItsVPC(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	cfg := e.edge.Config()
	storage := e.s3(cfg)
	bucket, key := aws.String("vpc-data"), aws.String("inside/file")
	account, name := aws.String("000000000000"), aws.String("private-data")
	mustOK[*s3.CreateBucketOutput](t)(storage.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	mustOK[*s3.PutObjectOutput](t)(storage.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key, Body: strings.NewReader("from the vpc")}))
	local := mustOK[*url.URL](t)(url.Parse(e.edge.URL))
	controlCfg := cfg
	controlCfg.HTTPClient = httpClientFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Host, r.URL.Host = r.URL.Host, local.Host
		return http.DefaultClient.Do(r)
	})
	control := s3control.NewFromConfig(controlCfg, func(o *s3control.Options) { o.HTTPSignerV4 = e.signer })

	home, other := e.vpc(t, "10.1.0.0/16"), e.vpc(t, "10.2.0.0/16")
	homeEndpoint, otherEndpoint := e.vpcEndpoint(t, home, "s3", ""), e.vpcEndpoint(t, other, "s3", "")
	ap := mustOK[*s3control.CreateAccessPointOutput](t)(control.CreateAccessPoint(ctx, &s3control.CreateAccessPointInput{
		AccountId: account, Name: name, Bucket: bucket, VpcConfiguration: &s3controltypes.VpcConfiguration{VpcId: aws.String(home)},
	}))
	got := mustOK[*s3control.GetAccessPointOutput](t)(control.GetAccessPoint(ctx, &s3control.GetAccessPointInput{AccountId: account, Name: name}))
	if got.NetworkOrigin != s3controltypes.NetworkOriginVpc || aws.ToString(got.VpcConfiguration.VpcId) != home {
		t.Fatalf("access point origin = %s, VPC = %+v", got.NetworkOrigin, got.VpcConfiguration)
	}
	allowAP := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":{"AWS":%q},"Action":"s3:GetObject","Resource":%q}}`, *account, *ap.AccessPointArn+"/object/*")
	mustOK[*s3control.PutAccessPointPolicyOutput](t)(control.PutAccessPointPolicy(ctx, &s3control.PutAccessPointPolicyInput{AccountId: account, Name: name, Policy: &allowAP}))
	delegate := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":%q,"Condition":{"StringEquals":{"s3:DataAccessPointAccount":%q}}}}`, "arn:aws:s3:::"+*bucket+"/*", *account)
	mustOK[*s3.PutBucketPolicyOutput](t)(storage.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: bucket, Policy: &delegate}))

	read := func(client *s3.Client, ref *string) error {
		out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: ref, Key: key})
		if err == nil {
			out.Body.Close()
		}
		return err
	}
	wantAPI(t, read(storage, ap.Alias), "AccessDenied", "Access Denied")
	mustRead := func(client *s3.Client, ref *string) {
		t.Helper()
		if err := read(client, ref); err != nil {
			t.Fatal(err)
		}
	}
	mustRead(e.s3(e.through(t, cfg, "s3", homeEndpoint)), ap.Alias)
	wantAPI(t, read(e.s3(e.through(t, cfg, "s3", otherEndpoint)), ap.Alias), "AccessDenied", "Access Denied")

	// The ARN form puts the access point in the host: NAME-ACCOUNT.vpce-ID.s3....
	arnClient := func(endpoint string) *s3.Client {
		c := e.through(t, cfg, "s3", endpoint)
		return s3.NewFromConfig(c, func(o *s3.Options) { o.HTTPSignerV4 = e.signer })
	}
	mustRead(arnClient(homeEndpoint), ap.AccessPointArn)
	wantAPI(t, read(arnClient(otherEndpoint), ap.AccessPointArn), "AccessDenied", "Access Denied")

	// Through an access point, the endpoint's policy has to allow the access point's ARN.
	ec2api := e.ec2(cfg)
	bucketOnly := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::%s/*"}}`, *bucket)
	mustOK[*ec2.ModifyVpcEndpointOutput](t)(ec2api.ModifyVpcEndpoint(ctx, &ec2.ModifyVpcEndpointInput{VpcEndpointId: aws.String(homeEndpoint), PolicyDocument: aws.String(bucketOnly)}))
	wantAPI(t, read(e.s3(e.through(t, cfg, "s3", homeEndpoint)), ap.Alias), "AccessDenied", "")
	viaAP := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":%q}}`, *ap.AccessPointArn+"/object/*")
	mustOK[*ec2.ModifyVpcEndpointOutput](t)(ec2api.ModifyVpcEndpoint(ctx, &ec2.ModifyVpcEndpointInput{VpcEndpointId: aws.String(homeEndpoint), PolicyDocument: aws.String(viaAP)}))
	mustRead(e.s3(e.through(t, cfg, "s3", homeEndpoint)), ap.Alias)
}
