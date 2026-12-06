package stack_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Directory buckets are authorized by s3express actions: an IAM user needs
// s3express:CreateSession on the bucket to read or write it.
func TestDirectoryBucketNeedsCreateSession(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	local := mustOK[*url.URL](t)(url.Parse(e.edge.URL))
	// Zonal hosts all reach the test edge.
	rewrite := httpClientFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Host, r.URL.Host = r.URL.Host, local.Host
		return http.DefaultClient.Do(r)
	})
	client := func(cfg aws.Config) *s3.Client {
		cfg.HTTPClient = rewrite
		return s3.NewFromConfig(cfg, func(o *s3.Options) {
			o.HTTPSignerV4 = e.signer
			o.DisableS3ExpressSessionAuth = aws.Bool(true)
		})
	}
	const bucket = "scratch--use1-az4--x-s3"
	root := client(e.edge.Config())
	mustOK[*s3.CreateBucketOutput](t)(root.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket), CreateBucketConfiguration: &types.CreateBucketConfiguration{
		Location: &types.LocationInfo{Name: aws.String("use1-az4"), Type: types.LocationTypeAvailabilityZone},
		Bucket:   &types.BucketInfo{DataRedundancy: types.DataRedundancySingleAvailabilityZone, Type: types.BucketTypeDirectory}}}))
	mustOK[*s3.PutObjectOutput](t)(root.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("a"), Body: strings.NewReader("a")}))

	arn, user := e.user(t, `{"Statement":{"Effect":"Allow","Action":"s3:*","Resource":"*"}}`)
	_, err := client(user).GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("a")})
	wantAPI(t, err, "AccessDenied", denied(arn, "s3express:CreateSession", "arn:aws:s3express:us-east-1:000000000000:bucket/"+bucket, "identity"))

	mustOK[*iam.PutUserPolicyOutput](t)(e.iam(e.edge.Config()).PutUserPolicy(ctx, &iam.PutUserPolicyInput{UserName: aws.String("alice"), PolicyName: aws.String("session"),
		PolicyDocument: aws.String(`{"Statement":{"Effect":"Allow","Action":"s3express:CreateSession","Resource":"arn:aws:s3express:us-east-1:000000000000:bucket/` + bucket + `"}}`)}))
	out := mustOK[*s3.GetObjectOutput](t)(client(user).GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("a")}))
	out.Body.Close()
}
