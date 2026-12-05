package stack_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// wantDenied fails unless err is an access-denied error naming action.
func wantDenied(t *testing.T, err error, action string) {
	t.Helper()
	var api smithy.APIError
	if !errors.As(err, &api) || !strings.Contains(api.ErrorCode(), "AccessDenied") || !strings.Contains(api.ErrorMessage(), action) {
		t.Fatalf("want access denied for %s, got %v", action, err)
	}
}

// API Gateway's management actions are HTTP methods: a user allowed
// apigateway:GET can read REST APIs but not create one (apigateway:POST).
func TestIAMAPIGatewayMethodActions(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	admin := apigw.NewFromConfig(e.edge.Config(), func(o *apigw.Options) { o.HTTPSignerV4 = e.signer })
	mustOK[*apigw.CreateRestApiOutput](t)(admin.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("existing")}))

	_, cfg := e.user(t, `{"Statement":[{"Effect":"Allow","Action":"apigateway:GET","Resource":"arn:aws:apigateway:us-east-1::/restapis*"}]}`)
	reader := apigw.NewFromConfig(cfg, func(o *apigw.Options) { o.HTTPSignerV4 = e.signer })
	apis := mustOK[*apigw.GetRestApisOutput](t)(reader.GetRestApis(ctx, &apigw.GetRestApisInput{}))
	if len(apis.Items) != 1 {
		t.Fatalf("GetRestApis = %d APIs, want 1", len(apis.Items))
	}
	_, err := reader.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("new")})
	wantDenied(t, err, "apigateway:POST")
}

// S3 checks a bucket subresource's Delete* call against its Put* permission,
// and names some subresource actions differently from the operation.
func TestIAMS3BucketSubresourceActions(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	bucket := aws.String("iam-cors")
	mustOK[*s3.CreateBucketOutput](t)(e.s3(e.edge.Config()).CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))

	_, cfg := e.user(t, `{"Statement":[{"Effect":"Allow","Action":"s3:PutBucketCORS","Resource":"arn:aws:s3:::iam-cors"}]}`)
	c := e.s3(cfg)
	cors := &s3types.CORSConfiguration{CORSRules: []s3types.CORSRule{{AllowedMethods: []string{"GET"}, AllowedOrigins: []string{"*"}}}}
	mustOK[*s3.PutBucketCorsOutput](t)(c.PutBucketCors(ctx, &s3.PutBucketCorsInput{Bucket: bucket, CORSConfiguration: cors}))
	mustOK[*s3.DeleteBucketCorsOutput](t)(c.DeleteBucketCors(ctx, &s3.DeleteBucketCorsInput{Bucket: bucket}))
	_, err := c.PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{Bucket: bucket, ServerSideEncryptionConfiguration: &s3types.ServerSideEncryptionConfiguration{
		Rules: []s3types.ServerSideEncryptionRule{{ApplyServerSideEncryptionByDefault: &s3types.ServerSideEncryptionByDefault{SSEAlgorithm: s3types.ServerSideEncryptionAes256}}}}})
	wantDenied(t, err, "s3:PutEncryptionConfiguration")
}
