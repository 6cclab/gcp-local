package stack_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	dynamodb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	iam "github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	kms "github.com/aws/aws-sdk-go-v2/service/kms"
	lambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	sns "github.com/aws/aws-sdk-go-v2/service/sns"
	sqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	sts "github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/awstest"
	"gcp-local/pkg/aws/stack"
	"gcp-local/pkg/containers"
	"gcp-local/pkg/containers/containerstest"
)

type httpClientFunc func(*http.Request) (*http.Response, error)

func (f httpClientFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

type clockSigner struct {
	*v4.Signer
	now func() time.Time
}

func (s clockSigner) SignHTTP(ctx context.Context, credentials aws.Credentials, r *http.Request, payload, service, region string, _ time.Time, options ...func(*v4.SignerOptions)) error {
	return s.Signer.SignHTTP(ctx, credentials, r, payload, service, region, s.now(), options...)
}

type iamTest struct {
	edge   *awstest.Stack
	clock  *awstest.Clock
	stack  *stack.Stack
	signer clockSigner
}

func openIAM(t *testing.T, mode string, runtime *containerstest.Runtime) iamTest {
	t.Helper()
	if runtime == nil {
		runtime = containerstest.New()
	}
	clock := awstest.NewClock()
	cfg := &awslocal.Config{StateDir: t.TempDir(), DefaultRegion: awslocal.DefaultRegion, IAMEnforcement: mode, VerifySignatures: true}
	st, err := stack.Open(cfg, stack.Options{Runtime: runtime, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	server := httptest.NewServer(st.Edge)
	t.Cleanup(server.Close)
	st.SetEndpoint(server.URL)
	edge := &awstest.Stack{URL: server.URL, Edge: st.Edge, Creds: st.Creds, StateDir: cfg.StateDir}
	return iamTest{edge: edge, clock: clock, stack: st, signer: clockSigner{Signer: v4.NewSigner(), now: clock.Now}}
}

func (e iamTest) iam(cfg aws.Config) *iam.Client {
	return iam.NewFromConfig(cfg, func(o *iam.Options) { o.HTTPSignerV4 = e.signer })
}
func (e iamTest) sqs(cfg aws.Config) *sqs.Client {
	return sqs.NewFromConfig(cfg, func(o *sqs.Options) { o.HTTPSignerV4 = e.signer })
}
func (e iamTest) s3(cfg aws.Config) *s3.Client {
	return s3.NewFromConfig(cfg, func(o *s3.Options) { o.HTTPSignerV4 = e.signer; o.UsePathStyle = true })
}
func (e iamTest) sts(cfg aws.Config) *sts.Client {
	return sts.NewFromConfig(cfg, func(o *sts.Options) { o.HTTPSignerV4 = e.signer })
}
func (e iamTest) kms(cfg aws.Config) *kms.Client {
	return kms.NewFromConfig(cfg, func(o *kms.Options) { o.HTTPSignerV4 = e.signer })
}

func mustOK[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}
func wantAPI(t *testing.T, err error, code, message string) {
	t.Helper()
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != code || message != "" && api.ErrorMessage() != message {
		t.Fatalf("want %s %q, got %v", code, message, err)
	}
}
func (e iamTest) user(t *testing.T, policyDocument string) (string, aws.Config) {
	t.Helper()
	ctx := t.Context()
	admin := e.iam(e.edge.Config())
	user := mustOK[*iam.CreateUserOutput](t)(admin.CreateUser(ctx, &iam.CreateUserInput{UserName: aws.String("alice")})).User
	if policyDocument != "" {
		mustOK[*iam.PutUserPolicyOutput](t)(admin.PutUserPolicy(ctx, &iam.PutUserPolicyInput{UserName: user.UserName, PolicyName: aws.String("access"), PolicyDocument: aws.String(policyDocument)}))
	}
	key := mustOK[*iam.CreateAccessKeyOutput](t)(admin.CreateAccessKey(ctx, &iam.CreateAccessKeyInput{UserName: user.UserName})).AccessKey
	return aws.ToString(user.Arn), e.edge.ConfigAs(aws.ToString(key.AccessKeyId), aws.ToString(key.SecretAccessKey), "")
}

func denied(principal, action, resource, kind string) string {
	return fmt.Sprintf("User: %s is not authorized to perform: %s on resource: %s because no %s-based policy allows the %s action", principal, action, resource, kind, action)
}

func TestIAMUserSQSAndS3(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	root := e.edge.Config()
	q := e.sqs(root)
	storage := e.s3(root)
	queue := mustOK[*sqs.CreateQueueOutput](t)(q.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("jobs")})).QueueUrl
	bucket := aws.String("iam-photos")
	mustOK[*s3.CreateBucketOutput](t)(storage.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	arn, cfg := e.user(t, `{"Statement":[{"Effect":"Allow","Action":"sqs:SendMessage","Resource":"arn:aws:sqs:us-east-1:000000000000:jobs"},{"Effect":"Allow","Action":["s3:PutObject","s3:GetObject"],"Resource":"arn:aws:s3:::iam-photos/allowed/*"}]}`)
	q = e.sqs(cfg)
	tls := httptest.NewTLSServer(e.stack.Edge)
	t.Cleanup(tls.Close)
	cfg.BaseEndpoint = aws.String(tls.URL)
	var uploadedWithTrailer bool
	cfg.HTTPClient = httpClientFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPut {
			for key, values := range r.Header {
				if strings.EqualFold(key, "X-Amz-Trailer") && len(values) > 0 {
					uploadedWithTrailer = true
				}
			}
		}
		return tls.Client().Do(r)
	})
	storage = e.s3(cfg)
	mustOK[*sqs.SendMessageOutput](t)(q.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: queue, MessageBody: aws.String("hello")}))
	_, err := q.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: queue})
	wantAPI(t, err, "AccessDenied", denied(arn, "sqs:DeleteQueue", "arn:aws:sqs:us-east-1:000000000000:jobs", "identity"))
	object := aws.String("allowed/hello world.txt")
	mustOK[*s3.PutObjectOutput](t)(storage.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: object, Body: strings.NewReader("chunked upload"), ChecksumAlgorithm: s3types.ChecksumAlgorithmCrc32}))
	if !uploadedWithTrailer {
		t.Fatal("S3 SDK upload did not use a streaming checksum trailer")
	}
	got := mustOK[*s3.GetObjectOutput](t)(storage.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: object}))
	defer got.Body.Close()
	if body := string(mustOK[[]byte](t)(io.ReadAll(got.Body))); body != "chunked upload" {
		t.Fatalf("body = %q", body)
	}
	_, err = storage.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String("private.txt")})
	wantAPI(t, err, "AccessDenied", denied(arn, "s3:GetObject", "arn:aws:s3:::iam-photos/private.txt", "identity"))
}

func TestSessionPolicyAndExpiry(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	root := e.edge.Config()
	admin := e.iam(root)
	name := aws.String("writer")
	role := mustOK[*iam.CreateRoleOutput](t)(admin.CreateRole(ctx, &iam.CreateRoleInput{RoleName: name, AssumeRolePolicyDocument: aws.String(`{"Statement":{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"sts:AssumeRole"}}`)})).Role
	mustOK[*iam.PutRolePolicyOutput](t)(admin.PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: name, PolicyName: aws.String("sqs"), PolicyDocument: aws.String(`{"Statement":{"Effect":"Allow","Action":"sqs:*","Resource":"*"}}`)}))
	q := e.sqs(root)
	queue := mustOK[*sqs.CreateQueueOutput](t)(q.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("jobs")})).QueueUrl
	session := mustOK[*sts.AssumeRoleOutput](t)(e.sts(root).AssumeRole(ctx, &sts.AssumeRoleInput{RoleArn: role.Arn, RoleSessionName: aws.String("reader"), DurationSeconds: aws.Int32(900), Policy: aws.String(`{"Statement":{"Effect":"Allow","Action":"sqs:ReceiveMessage","Resource":"*"}}`)}))
	c := session.Credentials
	q = e.sqs(e.edge.ConfigAs(aws.ToString(c.AccessKeyId), aws.ToString(c.SecretAccessKey), aws.ToString(c.SessionToken)))
	mustOK[*sqs.ReceiveMessageOutput](t)(q.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: queue}))
	_, err := q.SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: queue, MessageBody: aws.String("denied")})
	wantAPI(t, err, "AccessDenied", "User: "+aws.ToString(session.AssumedRoleUser.Arn)+" is not authorized to perform: sqs:SendMessage on resource: arn:aws:sqs:us-east-1:000000000000:jobs because no session policy allows the sqs:SendMessage action")
	e.clock.Advance(901 * time.Second)
	_, err = q.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: queue})
	wantAPI(t, err, "ExpiredToken", "")
}

func TestCrossAccountBucketAndKMSPolicy(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	arn, user := e.user(t, `{"Statement":{"Effect":"Allow","Action":["s3:GetObject","kms:DescribeKey"],"Resource":"*"}}`)
	root := e.edge.Config()
	other := e.edge.ConfigAs("111111111111", "test", "")
	bucket := aws.String("cross-account")
	key := aws.String("shared")
	owner := e.s3(other)
	mustOK[*s3.CreateBucketOutput](t)(owner.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	mustOK[*s3.PutObjectOutput](t)(owner.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key, Body: strings.NewReader("shared")}))
	reader := e.s3(user)
	_, err := reader.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key})
	wantAPI(t, err, "AccessDenied", denied(arn, "s3:GetObject", "arn:aws:s3:::cross-account/shared", "resource"))
	allow := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":{"AWS":%q},"Action":"s3:GetObject","Resource":"arn:aws:s3:::cross-account/*"}}`, arn)
	mustOK[*s3.PutBucketPolicyOutput](t)(owner.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: bucket, Policy: &allow}))
	found := mustOK[*s3.GetObjectOutput](t)(reader.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: key}))
	found.Body.Close()

	keys := e.kms(root)
	defaultKey := mustOK[*kms.CreateKeyOutput](t)(keys.CreateKey(ctx, &kms.CreateKeyInput{})).KeyMetadata
	mustOK[*kms.DescribeKeyOutput](t)(e.kms(user).DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: defaultKey.KeyId}))
	custom := `{"Statement":{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"kms:PutKeyPolicy","Resource":"*"}}`
	locked := mustOK[*kms.CreateKeyOutput](t)(keys.CreateKey(ctx, &kms.CreateKeyInput{Policy: &custom})).KeyMetadata
	_, err = e.kms(user).DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: locked.KeyId})
	wantAPI(t, err, "AccessDeniedException", denied(arn, "kms:DescribeKey", aws.ToString(locked.Arn), "resource"))
}

func TestSNSDeliveryRequiresQueuePolicy(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	root := e.edge.Config()
	q := e.sqs(root)
	pub := sns.NewFromConfig(root, func(o *sns.Options) { o.HTTPSignerV4 = e.signer })
	queue := mustOK[*sqs.CreateQueueOutput](t)(q.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("jobs")})).QueueUrl
	topic := mustOK[*sns.CreateTopicOutput](t)(pub.CreateTopic(ctx, &sns.CreateTopicInput{Name: aws.String("events")})).TopicArn
	const queueARN = "arn:aws:sqs:us-east-1:000000000000:jobs"
	mustOK[*sns.SubscribeOutput](t)(pub.Subscribe(ctx, &sns.SubscribeInput{TopicArn: topic, Protocol: aws.String("sqs"), Endpoint: aws.String(queueARN)}))
	publish := func() {
		mustOK[*sns.PublishOutput](t)(pub.Publish(ctx, &sns.PublishInput{TopicArn: topic, Message: aws.String("event")}))
		e.stack.Tick(ctx)
	}
	messages := func() int {
		return len(mustOK[*sqs.ReceiveMessageOutput](t)(q.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: queue})).Messages)
	}
	publish()
	if messages() != 0 {
		t.Fatal("SNS delivered without a queue policy")
	}
	grant := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":{"Service":"sns.amazonaws.com"},"Action":"sqs:SendMessage","Resource":%q,"Condition":{"ArnEquals":{"aws:SourceArn":%q},"StringEquals":{"aws:SourceAccount":"000000000000"}}}}`, queueARN, aws.ToString(topic))
	mustOK[*sqs.SetQueueAttributesOutput](t)(q.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{QueueUrl: queue, Attributes: map[string]string{"Policy": grant}}))
	publish()
	if messages() != 1 {
		t.Fatal("SNS delivery with a queue policy was not received")
	}
}

func TestLambdaExecutionRole(t *testing.T) {
	ctx := t.Context()
	runtime := containerstest.New()
	type callbackResult struct {
		ARN                     string
		identity, send, receive error
	}
	callback := make(chan callbackResult, 1)
	var e iamTest
	var queue *string
	runtime.Handler = func(c containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			config := e.edge.ConfigAs(c.Env["AWS_ACCESS_KEY_ID"], c.Env["AWS_SECRET_ACCESS_KEY"], c.Env["AWS_SESSION_TOKEN"])
			identity, err := e.sts(config).GetCallerIdentity(r.Context(), &sts.GetCallerIdentityInput{})
			result := callbackResult{identity: err}
			if err == nil {
				result.ARN = aws.ToString(identity.Arn)
				client := e.sqs(config)
				_, result.send = client.SendMessage(r.Context(), &sqs.SendMessageInput{QueueUrl: queue, MessageBody: aws.String("from Lambda")})
				_, result.receive = client.ReceiveMessage(r.Context(), &sqs.ReceiveMessageInput{QueueUrl: queue})
			}
			callback <- result
			json.NewEncoder(w).Encode(map[string]bool{"ok": result.identity == nil && result.send == nil})
		})
	}
	e = openIAM(t, "enforce", runtime)
	root := e.edge.Config()
	queue = mustOK[*sqs.CreateQueueOutput](t)(e.sqs(root).CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("function-output")})).QueueUrl
	trust := `{"Statement":{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}}`
	role := mustOK[*iam.CreateRoleOutput](t)(e.iam(root).CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("work"), AssumeRolePolicyDocument: &trust})).Role
	mustOK[*iam.PutRolePolicyOutput](t)(e.iam(root).PutRolePolicy(ctx, &iam.PutRolePolicyInput{
		RoleName: role.RoleName, PolicyName: aws.String("send"), PolicyDocument: aws.String(`{"Statement":{"Effect":"Allow","Action":"sqs:SendMessage","Resource":"arn:aws:sqs:us-east-1:000000000000:function-output"}}`),
	}))
	functions := lambda.NewFromConfig(root, func(o *lambda.Options) { o.HTTPSignerV4 = e.signer })
	name := aws.String("function")
	mustOK[*lambda.CreateFunctionOutput](t)(functions.CreateFunction(ctx, &lambda.CreateFunctionInput{FunctionName: name,
		Role: role.Arn, PackageType: lambdatypes.PackageTypeImage, Code: &lambdatypes.FunctionCode{ImageUri: aws.String("test-image")}}))
	mustOK[*lambda.InvokeOutput](t)(functions.Invoke(ctx, &lambda.InvokeInput{FunctionName: name, Payload: []byte(`{}`)}))
	select {
	case result := <-callback:
		if result.identity != nil || result.send != nil {
			t.Fatalf("callback identity error = %v, send error = %v", result.identity, result.send)
		}
		if result.ARN != "arn:aws:sts::000000000000:assumed-role/work/aws-local" {
			t.Fatalf("callback ran as %s", result.ARN)
		}
		wantAPI(t, result.receive, "AccessDenied", denied(result.ARN, "sqs:ReceiveMessage", "arn:aws:sqs:us-east-1:000000000000:function-output", "identity"))
	default:
		t.Fatal("Lambda callback did not run")
	}
}

func TestSignatureWrongSecretAndExpiredPresign(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	bad := e.sts(e.edge.ConfigAs("test", "wrong", ""))
	_, err := bad.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	wantAPI(t, err, "SignatureDoesNotMatch", "")
	r := mustOK[*http.Request](t)(http.NewRequest(http.MethodGet, e.edge.URL+"/bucket/object?X-Amz-Expires=30", nil))
	signed, _, err := e.signer.Signer.PresignHTTP(ctx, aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, r, "UNSIGNED-PAYLOAD", "s3", "us-east-1", e.clock.Now(), func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(31 * time.Second)
	res := mustOK[*http.Response](t)(http.Get(signed))
	defer res.Body.Close()
	body := mustOK[[]byte](t)(io.ReadAll(res.Body))
	if res.StatusCode != 403 || !bytes.Contains(body, []byte("<Message>Request has expired</Message>")) {
		t.Fatalf("%d: %s", res.StatusCode, body)
	}
}

func TestIAMLogMode(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "log", nil)
	queue := mustOK[*sqs.CreateQueueOutput](t)(e.sqs(e.edge.Config()).CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("jobs")})).QueueUrl
	arn, config := e.user(t, "")
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	mustOK[*sqs.SendMessageOutput](t)(e.sqs(config).SendMessage(ctx, &sqs.SendMessageInput{QueueUrl: queue, MessageBody: aws.String("allowed in log mode")}))
	if !strings.Contains(logs.String(), denied(arn, "sqs:SendMessage", "arn:aws:sqs:us-east-1:000000000000:jobs", "identity")) {
		t.Fatalf("denial log = %q", logs.String())
	}
}

func TestIAMSimulationUsesTheEvaluator(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	const grant = `{"Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::photos/*"},{"Effect":"Deny","Action":"s3:GetObject","Resource":"arn:aws:s3:::photos/private/*"}]}`
	principal, _ := e.user(t, grant)
	admin := e.iam(e.edge.Config())
	resources := []string{"arn:aws:s3:::photos/public.jpg", "arn:aws:s3:::photos/private/one.jpg", "arn:aws:s3:::other/one.jpg"}
	actions := []string{"s3:GetObject"}
	custom := mustOK[*iam.SimulateCustomPolicyOutput](t)(admin.SimulateCustomPolicy(ctx, &iam.SimulateCustomPolicyInput{
		ActionNames: actions, ResourceArns: resources, PolicyInputList: []string{grant},
	}))
	identity := mustOK[*iam.SimulatePrincipalPolicyOutput](t)(admin.SimulatePrincipalPolicy(ctx, &iam.SimulatePrincipalPolicyInput{
		ActionNames: actions, ResourceArns: resources, PolicySourceArn: &principal,
	}))
	for _, results := range [][]iamtypes.EvaluationResult{custom.EvaluationResults, identity.EvaluationResults} {
		if len(results) != 3 {
			t.Fatalf("evaluation results = %+v", results)
		}
		for i, want := range []string{"allowed", "explicitDeny", "implicitDeny"} {
			if string(results[i].EvalDecision) != want || aws.ToString(results[i].EvalResourceName) != resources[i] {
				t.Errorf("evaluation %d = %+v, want %s on %s", i, results[i], want, resources[i])
			}
		}
	}
}

func TestDynamoDBDenialPrecedesProxy(t *testing.T) {
	runtime := containerstest.New()
	e := openIAM(t, "enforce", runtime)
	arn, cfg := e.user(t, "")
	client := dynamodb.NewFromConfig(cfg, func(o *dynamodb.Options) { o.HTTPSignerV4 = e.signer })
	_, err := client.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String("records"), Key: map[string]dynamodbtypes.AttributeValue{"id": &dynamodbtypes.AttributeValueMemberS{Value: "item"}}})
	wantAPI(t, err, "AccessDeniedException", denied(arn, "dynamodb:GetItem", "arn:aws:dynamodb:us-east-1:000000000000:table/records", "identity"))
	runtime.Mu.Lock()
	defer runtime.Mu.Unlock()
	if len(runtime.Started) != 0 {
		t.Fatalf("denied request started DynamoDB Local")
	}
}

func TestRoleTrustWebIdentityConditions(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	root := e.edge.Config()
	provider := "arn:aws:iam::000000000000:oidc-provider/issuer.example.test"
	trust := fmt.Sprintf(`{"Statement":{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringEquals":{"issuer.example.test:aud":"sts.amazonaws.com"},"StringLike":{"issuer.example.test:sub":"repo:local/*"}}}}`, provider)
	role := mustOK[*iam.CreateRoleOutput](t)(e.iam(root).CreateRole(t.Context(), &iam.CreateRoleInput{RoleName: aws.String("federated"), AssumeRolePolicyDocument: &trust})).Role
	client := e.sts(root)
	call := func(subject string) (*sts.AssumeRoleWithWebIdentityOutput, error) {
		payload, _ := json.Marshal(map[string]string{"iss": "https://issuer.example.test", "aud": "sts.amazonaws.com", "sub": subject})
		token := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + ".unused"
		return client.AssumeRoleWithWebIdentity(t.Context(), &sts.AssumeRoleWithWebIdentityInput{
			RoleArn: role.Arn, RoleSessionName: aws.String("workflow"), WebIdentityToken: &token,
		})
	}
	result := mustOK[*sts.AssumeRoleWithWebIdentityOutput](t)(call("repo:local/build"))
	if aws.ToString(result.SubjectFromWebIdentityToken) != "repo:local/build" {
		t.Fatalf("web identity output: %+v", result)
	}
	_, err := call("repo:other/build")
	wantAPI(t, err, "AccessDenied", denied(provider, "sts:AssumeRoleWithWebIdentity", aws.ToString(role.Arn), "resource"))
}
