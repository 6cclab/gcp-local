package stack_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	controltypes "github.com/aws/aws-sdk-go-v2/service/s3control/types"
)

// A Batch Operations job runs as its role: the role needs a permission for
// each action its tasks take, and the report shows the denials.
func TestS3BatchJobRunsAsItsRole(t *testing.T) {
	e := openIAM(t, "enforce", nil)
	ctx := t.Context()
	admin := e.edge.Config()
	storage := e.s3(admin)
	const account = "000000000000"
	for _, bucket := range []string{"batch-src", "batch-reports"} {
		mustOK[*s3.CreateBucketOutput](t)(storage.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}))
	}
	mustOK[*s3.PutObjectOutput](t)(storage.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("batch-src"), Key: aws.String("a.txt"), Body: strings.NewReader("a")}))
	manifest := mustOK[*s3.PutObjectOutput](t)(storage.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("batch-reports"), Key: aws.String("manifest.csv"), Body: strings.NewReader("batch-src,a.txt\n")}))

	role := mustOK[*iam.CreateRoleOutput](t)(e.iam(admin).CreateRole(ctx, &iam.CreateRoleInput{
		RoleName:                 aws.String("batch"),
		AssumeRolePolicyDocument: aws.String(`{"Statement":{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"batchoperations.s3.amazonaws.com"}}}`),
	})).Role
	rolePolicy := func(name, statements string) {
		t.Helper()
		mustOK[*iam.PutRolePolicyOutput](t)(e.iam(admin).PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: role.RoleName, PolicyName: aws.String(name),
			PolicyDocument: aws.String(`{"Statement":[` + statements + `]}`)}))
	}
	rolePolicy("manifest-and-report", `{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::batch-reports/*"}`)

	local := mustOK[*url.URL](t)(url.Parse(e.edge.URL))
	cfg := admin
	cfg.HTTPClient = httpClientFunc(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.Host, r.URL.Host = r.URL.Host, local.Host
		return http.DefaultClient.Do(r)
	})
	control := s3control.NewFromConfig(cfg, func(o *s3control.Options) { o.HTTPSignerV4 = e.signer })
	run := func(token string) []string {
		t.Helper()
		job := mustOK[*s3control.CreateJobOutput](t)(control.CreateJob(ctx, &s3control.CreateJobInput{
			AccountId: aws.String(account), ClientRequestToken: aws.String(token), Priority: aws.Int32(1), RoleArn: role.Arn,
			Manifest: &controltypes.JobManifest{
				Location: &controltypes.JobManifestLocation{ObjectArn: aws.String("arn:aws:s3:::batch-reports/manifest.csv"), ETag: manifest.ETag},
				Spec: &controltypes.JobManifestSpec{Format: controltypes.JobManifestFormatS3BatchOperationsCsv20180820,
					Fields: []controltypes.JobManifestFieldName{controltypes.JobManifestFieldNameBucket, controltypes.JobManifestFieldNameKey}}},
			Operation: &controltypes.JobOperation{S3PutObjectTagging: &controltypes.S3SetObjectTaggingOperation{
				TagSet: []controltypes.S3Tag{{Key: aws.String("batch"), Value: aws.String("done")}}}},
			Report: &controltypes.JobReport{Enabled: true, Bucket: aws.String("arn:aws:s3:::batch-reports"), Prefix: aws.String(token),
				Format: controltypes.JobReportFormatReportCsv20180820, ReportScope: controltypes.JobReportScopeAllTasks},
		}))
		for i := 0; i < 6; i++ {
			e.clock.Advance(time.Second)
			e.stack.Tick(ctx)
		}
		done := mustOK[*s3control.DescribeJobOutput](t)(control.DescribeJob(ctx, &s3control.DescribeJobInput{AccountId: aws.String(account), JobId: job.JobId})).Job
		if done.Status != controltypes.JobStatusComplete {
			t.Fatalf("job %s is %s: %+v", token, done.Status, done.FailureReasons)
		}
		listing := mustOK[*s3.ListObjectsV2Output](t)(storage.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("batch-reports"), Prefix: aws.String(token + "/job-" + *job.JobId + "/results/")}))
		if len(listing.Contents) != 1 {
			t.Fatalf("report objects for %s: %+v", token, listing.Contents)
		}
		out := mustOK[*s3.GetObjectOutput](t)(storage.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("batch-reports"), Key: listing.Contents[0].Key}))
		defer out.Body.Close()
		var body strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := out.Body.Read(buf)
			body.Write(buf[:n])
			if err != nil {
				break
			}
		}
		return strings.Split(strings.TrimSpace(body.String()), "\n")
	}

	lines := run("denied")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "batch-src,a.txt,,failed,AccessDenied,403,") {
		t.Fatalf("report without the permission = %q", lines)
	}
	rolePolicy("tag", `{"Effect":"Allow","Action":"s3:PutObjectTagging","Resource":"arn:aws:s3:::batch-src/*"}`)
	lines = run("allowed")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "batch-src,a.txt,,succeeded,,200,") {
		t.Fatalf("report with the permission = %q", lines)
	}
	tags := mustOK[*s3.GetObjectTaggingOutput](t)(storage.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("batch-src"), Key: aws.String("a.txt")}))
	if len(tags.TagSet) != 1 || aws.ToString(tags.TagSet[0].Value) != "done" {
		t.Errorf("tags = %+v", tags.TagSet)
	}
}
