package s3_test

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3control"
	controltypes "github.com/aws/aws-sdk-go-v2/service/s3control/types"
)

var noReport = &controltypes.JobReport{Enabled: false}

const batchRole = "arn:aws:iam::000000000000:role/batch"

// manifest stores a CSV manifest and returns the job's manifest settings.
func (e *env) manifest(t *testing.T, bucket, key, body string) *controltypes.JobManifest {
	t.Helper()
	out := e.put(t, bucket, key, body)
	return &controltypes.JobManifest{
		Location: &controltypes.JobManifestLocation{ObjectArn: aws.String("arn:aws:s3:::" + bucket + "/" + key), ETag: out.ETag},
		Spec: &controltypes.JobManifestSpec{Format: controltypes.JobManifestFormatS3BatchOperationsCsv20180820,
			Fields: []controltypes.JobManifestFieldName{controltypes.JobManifestFieldNameBucket, controltypes.JobManifestFieldNameKey}},
	}
}

// runJob steps the clock and ticks until the job reaches a status.
func (e *env) runJob(t *testing.T, control *s3control.Client, id *string, want string) *controltypes.JobDescriptor {
	t.Helper()
	for i := 0; i < 8; i++ {
		out, err := control.DescribeJob(t.Context(), &s3control.DescribeJobInput{AccountId: aws.String(testAccount), JobId: id})
		if err != nil {
			t.Fatal(err)
		}
		if string(out.Job.Status) == want {
			return out.Job
		}
		e.clock.Advance(time.Second)
		e.svc.Tick(t.Context())
	}
	t.Fatalf("the job never reached %s", want)
	return nil
}

func TestBatchOperationsTagging(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	control := e.controlClient(t)
	e.bucket(t, "src")
	e.bucket(t, "reports")
	e.put(t, "src", "a.txt", "a")
	e.put(t, "src", "dir/b c.txt", "b")
	manifest := e.manifest(t, "reports", "manifest.csv", "src,a.txt\nsrc,dir/b%20c.txt\nsrc,missing.txt\n")

	job, err := control.CreateJob(ctx, &s3control.CreateJobInput{
		AccountId: aws.String(testAccount), ClientRequestToken: aws.String("token-1"), Priority: aws.Int32(10), RoleArn: aws.String(batchRole),
		Description: aws.String("tag everything"), Manifest: manifest,
		Operation: &controltypes.JobOperation{S3PutObjectTagging: &controltypes.S3SetObjectTaggingOperation{
			TagSet: []controltypes.S3Tag{{Key: aws.String("batch"), Value: aws.String("done")}}}},
		Report: &controltypes.JobReport{Enabled: true, Bucket: aws.String("arn:aws:s3:::reports"), Prefix: aws.String("out"),
			Format: controltypes.JobReportFormatReportCsv20180820, ReportScope: controltypes.JobReportScopeAllTasks},
	})
	if err != nil {
		t.Fatal(err)
	}
	again, err := control.CreateJob(ctx, &s3control.CreateJobInput{Report: noReport, AccountId: aws.String(testAccount), ClientRequestToken: aws.String("token-1"),
		Priority: aws.Int32(10), RoleArn: aws.String(batchRole), Manifest: manifest,
		Operation: &controltypes.JobOperation{S3DeleteObjectTagging: &controltypes.S3DeleteObjectTaggingOperation{}}})
	if err != nil || aws.ToString(again.JobId) != aws.ToString(job.JobId) {
		t.Errorf("a repeated client token = %v, %v; want the same job", again, err)
	}

	described := e.runJob(t, control, job.JobId, "New")
	if aws.ToString(described.Description) != "tag everything" || described.Priority != 10 || described.Operation == nil || described.Operation.S3PutObjectTagging == nil {
		t.Errorf("new job = %+v", described)
	}
	var seen []string
	for i := 0; i < 8; i++ {
		e.clock.Advance(time.Second)
		e.svc.Tick(ctx)
		out, err := control.DescribeJob(ctx, &s3control.DescribeJobInput{AccountId: aws.String(testAccount), JobId: job.JobId})
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, string(out.Job.Status))
		if string(out.Job.Status) == "Complete" {
			break
		}
	}
	if strings.Join(seen, ",") != "Preparing,Ready,Active,Complete" {
		t.Fatalf("job statuses = %v", seen)
	}
	done := e.runJob(t, control, job.JobId, "Complete")
	progress := done.ProgressSummary
	if aws.ToInt64(progress.TotalNumberOfTasks) != 3 || aws.ToInt64(progress.NumberOfTasksSucceeded) != 2 || aws.ToInt64(progress.NumberOfTasksFailed) != 1 || done.TerminationDate == nil {
		t.Errorf("progress = %+v, termination %v", progress, done.TerminationDate)
	}
	for _, key := range []string{"a.txt", "dir/b c.txt"} {
		tags, err := e.c.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("src"), Key: aws.String(key)})
		if err != nil || len(tags.TagSet) != 1 || aws.ToString(tags.TagSet[0].Value) != "done" {
			t.Errorf("tags of %s = %+v, %v", key, tags, err)
		}
	}

	list, err := e.c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("reports"), Prefix: aws.String("out/job-" + aws.ToString(job.JobId) + "/")})
	if err != nil || len(list.Contents) != 2 {
		t.Fatalf("report objects = %+v, %v", list, err)
	}
	var csvKey string
	for _, o := range list.Contents {
		if strings.HasSuffix(aws.ToString(o.Key), ".csv") {
			csvKey = aws.ToString(o.Key)
		}
	}
	report, err := e.c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("reports"), Key: aws.String(csvKey)})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(report.Body)
	report.Body.Close()
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 3 || lines[0] != "src,a.txt,,succeeded,,200,Successfully set tags" || !strings.HasPrefix(lines[1], "src,dir/b%20c.txt,,succeeded") ||
		!strings.HasPrefix(lines[2], "src,missing.txt,,failed,NoSuchKey,404,") {
		t.Errorf("report = %q", lines)
	}

	jobs, err := control.ListJobs(ctx, &s3control.ListJobsInput{AccountId: aws.String(testAccount), JobStatuses: []controltypes.JobStatus{controltypes.JobStatusComplete}})
	if err != nil || len(jobs.Jobs) != 1 || aws.ToString(jobs.Jobs[0].JobId) != aws.ToString(job.JobId) {
		t.Errorf("complete jobs = %+v, %v", jobs, err)
	}
	if jobs, err := control.ListJobs(ctx, &s3control.ListJobsInput{AccountId: aws.String(testAccount), JobStatuses: []controltypes.JobStatus{controltypes.JobStatusActive}}); err != nil || len(jobs.Jobs) != 0 {
		t.Errorf("active jobs = %+v, %v", jobs, err)
	}
}

func TestBatchOperationsConfirmationAndCancel(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	control := e.controlClient(t)
	e.bucket(t, "src")
	e.put(t, "src", "a.txt", "a")
	manifest := e.manifest(t, "src", "manifest.csv", "src,a.txt\n")
	create := func(token string, confirm bool, priority int32) *string {
		t.Helper()
		out, err := control.CreateJob(ctx, &s3control.CreateJobInput{Report: noReport, AccountId: aws.String(testAccount), ClientRequestToken: aws.String(token),
			Priority: aws.Int32(priority), RoleArn: aws.String(batchRole), ConfirmationRequired: aws.Bool(confirm), Manifest: manifest,
			Operation: &controltypes.JobOperation{S3DeleteObjectTagging: &controltypes.S3DeleteObjectTaggingOperation{}}})
		if err != nil {
			t.Fatal(err)
		}
		return out.JobId
	}
	waiting := create("confirm", true, 1)
	e.runJob(t, control, waiting, "Suspended")
	if _, err := control.UpdateJobStatus(ctx, &s3control.UpdateJobStatusInput{AccountId: aws.String(testAccount), JobId: waiting, RequestedJobStatus: controltypes.RequestedJobStatusReady}); err != nil {
		t.Fatal(err)
	}
	e.runJob(t, control, waiting, "Complete")
	if _, err := control.UpdateJobStatus(ctx, &s3control.UpdateJobStatusInput{AccountId: aws.String(testAccount), JobId: waiting, RequestedJobStatus: controltypes.RequestedJobStatusCancelled}); code(err) != "JobStatusException" {
		t.Errorf("cancelling a complete job = %v", err)
	}

	cancelled := create("cancel", false, 1)
	got, err := control.UpdateJobStatus(ctx, &s3control.UpdateJobStatusInput{AccountId: aws.String(testAccount), JobId: cancelled,
		RequestedJobStatus: controltypes.RequestedJobStatusCancelled, StatusUpdateReason: aws.String("not needed")})
	if err != nil || got.Status != controltypes.JobStatusCancelled || aws.ToString(got.StatusUpdateReason) != "not needed" {
		t.Fatalf("cancel = %+v, %v", got, err)
	}
	e.clock.Advance(5 * time.Second)
	e.svc.Tick(ctx)
	if out, _ := control.DescribeJob(ctx, &s3control.DescribeJobInput{AccountId: aws.String(testAccount), JobId: cancelled}); out.Job.Status != controltypes.JobStatusCancelled {
		t.Errorf("a cancelled job ran: %+v", out.Job)
	}

	prio, err := control.UpdateJobPriority(ctx, &s3control.UpdateJobPriorityInput{AccountId: aws.String(testAccount), JobId: waiting, Priority: 99})
	if err != nil || prio.Priority != 99 {
		t.Errorf("priority = %+v, %v", prio, err)
	}
	if _, err := control.DescribeJob(ctx, &s3control.DescribeJobInput{AccountId: aws.String(testAccount), JobId: aws.String("nope")}); code(err) != "NotFoundException" {
		t.Errorf("describe of an unknown job = %v", err)
	}
	if _, err := control.CreateJob(ctx, &s3control.CreateJobInput{Report: noReport, AccountId: aws.String(testAccount), ClientRequestToken: aws.String("bad"), Priority: aws.Int32(1), RoleArn: aws.String(batchRole),
		Manifest: manifest, Operation: &controltypes.JobOperation{S3ReplicateObject: &controltypes.S3ReplicateObjectOperation{}}}); code(err) != "InvalidRequestException" {
		t.Errorf("a replication job = %v", err)
	}

	// A manifest whose ETag changed fails the job when it prepares.
	changed := create("changed", false, 1)
	e.put(t, "src", "manifest.csv", "src,other.txt\n")
	failed := e.runJob(t, control, changed, "Failed")
	if len(failed.FailureReasons) != 1 || aws.ToString(failed.FailureReasons[0].FailureCode) != "InvalidManifest" {
		t.Errorf("failure reasons = %+v", failed.FailureReasons)
	}
}

func TestBatchOperationsCopyAndLambda(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	control := e.controlClient(t)
	e.bucket(t, "src")
	e.bucket(t, "dst")
	e.put(t, "src", "a.txt", "alpha")
	e.put(t, "src", "b.txt", "bravo")
	manifest := e.manifest(t, "src", "manifest.csv", "src,a.txt\nsrc,b.txt\n")
	copyJob, err := control.CreateJob(ctx, &s3control.CreateJobInput{Report: noReport, AccountId: aws.String(testAccount), ClientRequestToken: aws.String("copy"),
		Priority: aws.Int32(1), RoleArn: aws.String(batchRole), Manifest: manifest,
		Operation: &controltypes.JobOperation{S3PutObjectCopy: &controltypes.S3CopyObjectOperation{
			TargetResource: aws.String("arn:aws:s3:::dst"), TargetKeyPrefix: aws.String("copied/"), StorageClass: controltypes.S3StorageClassStandardIa}}})
	if err != nil {
		t.Fatal(err)
	}
	e.runJob(t, control, copyJob.JobId, "Complete")
	head, err := e.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("dst"), Key: aws.String("copied/a.txt")})
	if err != nil || string(head.StorageClass) != "STANDARD_IA" {
		t.Errorf("copied object = %+v, %v", head, err)
	}

	lambda := &fakeLambda{handle: func(_ context.Context, _ string, payload []byte) ([]byte, error) {
		var event struct {
			InvocationSchemaVersion, InvocationID string
			Job                                   struct {
				ID            string
				UserArguments map[string]string
			}
			Tasks []struct{ TaskID, S3Key, S3BucketArn string }
		}
		if err := json.Unmarshal(payload, &event); err != nil {
			return nil, err
		}
		result := "Succeeded"
		if event.Tasks[0].S3Key == "b.txt" {
			result = "PermanentFailure"
		}
		return json.Marshal(map[string]any{"invocationSchemaVersion": event.InvocationSchemaVersion, "invocationId": event.InvocationID,
			"results": []map[string]string{{"taskId": event.Tasks[0].TaskID, "resultCode": result, "resultString": event.Job.UserArguments["mode"] + " " + event.Tasks[0].S3Key}}})
	}}
	e.targets.Register("lambda", lambda)
	invokeJob, err := control.CreateJob(ctx, &s3control.CreateJobInput{AccountId: aws.String(testAccount), ClientRequestToken: aws.String("lambda"),
		Priority: aws.Int32(1), RoleArn: aws.String(batchRole), Manifest: manifest,
		Operation: &controltypes.JobOperation{LambdaInvoke: &controltypes.LambdaInvokeOperation{
			FunctionArn: aws.String(upperFunction), InvocationSchemaVersion: aws.String("2.0"), UserArguments: map[string]string{"mode": "scan"}}},
		Report: &controltypes.JobReport{Enabled: true, Bucket: aws.String("arn:aws:s3:::dst"), Format: controltypes.JobReportFormatReportCsv20180820, ReportScope: controltypes.JobReportScopeFailedTasksOnly}})
	if err != nil {
		t.Fatal(err)
	}
	done := e.runJob(t, control, invokeJob.JobId, "Complete")
	if aws.ToInt64(done.ProgressSummary.NumberOfTasksSucceeded) != 1 || aws.ToInt64(done.ProgressSummary.NumberOfTasksFailed) != 1 || len(lambda.seen()) != 2 {
		t.Errorf("lambda job progress = %+v after %d invocations", done.ProgressSummary, len(lambda.seen()))
	}
	list, err := e.c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("dst"), Prefix: aws.String("job-" + aws.ToString(invokeJob.JobId) + "/results/")})
	if err != nil || len(list.Contents) != 1 {
		t.Fatalf("report = %+v, %v", list, err)
	}
	report, _ := e.c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("dst"), Key: list.Contents[0].Key})
	body, _ := io.ReadAll(report.Body)
	report.Body.Close()
	if got := strings.TrimSpace(string(body)); got != "src,b.txt,,failed,PermanentFailure,500,scan b.txt" {
		t.Errorf("failed-tasks report = %q", got)
	}
}
