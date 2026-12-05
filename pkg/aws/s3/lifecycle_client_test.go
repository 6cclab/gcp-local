package s3_test

import (
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestLifecycleOnClock(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	bucket := aws.String("lifecycle-test")
	e.bucket(t, *bucket)
	_, err := e.c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: bucket, VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}})
	check(err)
	filter := func(prefix string) *types.LifecycleRuleFilter {
		return &types.LifecycleRuleFilter{Prefix: aws.String(prefix)}
	}
	_, err = e.c.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: bucket, LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{
			{ID: aws.String("expire / data"), Status: types.ExpirationStatusEnabled, Filter: filter("expire/"), Expiration: &types.LifecycleExpiration{Days: aws.Int32(1)}},
			{ID: aws.String("retain"), Status: types.ExpirationStatusEnabled, Filter: filter("keep/"), NoncurrentVersionExpiration: &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(1), NewerNoncurrentVersions: aws.Int32(1)}},
			{ID: aws.String("transition"), Status: types.ExpirationStatusEnabled, Filter: filter("cold/"), Transitions: []types.Transition{{Days: aws.Int32(1), StorageClass: types.TransitionStorageClassGlacier}}},
			{ID: aws.String("abort"), Status: types.ExpirationStatusEnabled, Filter: filter("uploads/"), AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(1)}},
		}},
	})
	check(err)
	const queue = "arn:aws:sqs:us-east-1:000000000000:lifecycle"
	_, err = e.c.PutBucketNotificationConfiguration(ctx, &s3.PutBucketNotificationConfigurationInput{
		Bucket: bucket, NotificationConfiguration: &types.NotificationConfiguration{EventBridgeConfiguration: &types.EventBridgeConfiguration{}, QueueConfigurations: []types.QueueConfiguration{
			{QueueArn: aws.String(queue), Events: []types.Event{types.EventS3LifecycleExpiration, types.EventS3LifecycleTransition}},
		}},
	})
	check(err)

	put := func(key, body string) *string {
		t.Helper()
		out, err := e.c.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String(key), Body: strings.NewReader(body)})
		check(err)
		return out.VersionId
	}
	head := func(key string, version *string) (*s3.HeadObjectOutput, error) {
		return e.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: bucket, Key: aws.String(key), VersionId: version})
	}
	put("expire/report", "data")
	oldest := put("keep/report", "oldest")
	put("cold/report", strings.Repeat("x", 128*1024))

	upload, err := e.c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: bucket, Key: aws.String("uploads/pending")})
	check(err)
	_, err = e.c.UploadPart(ctx, &s3.UploadPartInput{Bucket: bucket, Key: aws.String("uploads/pending"), UploadId: upload.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader("data")})
	check(err)

	const header = `expiry-date="Sun, 06 Dec 2026 00:00:00 GMT", rule-id="expire%20%2F%20data"`
	out, err := head("expire/report", nil)
	check(err)
	if got := aws.ToString(out.Expiration); got != header {
		t.Errorf("HEAD expiration = %q, want %q", got, header)
	}
	got, err := e.c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String("expire/report")})
	check(err)
	got.Body.Close()
	if aws.ToString(got.Expiration) != header {
		t.Errorf("GET expiration = %v", got.Expiration)
	}

	e.clock.Advance(24 * time.Hour)
	retained := put("keep/report", "retained")
	current := put("keep/report", "current")
	e.clock.Advance(12*time.Hour - time.Second)
	e.svc.Tick(ctx)
	_, err = head("expire/report", nil)
	check(err)

	e.clock.Advance(time.Second)
	e.svc.Tick(ctx)
	_, err = head("expire/report", nil)
	if code(err) != "NotFound" {
		t.Fatalf("expired current version: %v", err)
	}
	versions, err := e.c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: bucket, Prefix: aws.String("expire/")})
	check(err)
	if len(versions.DeleteMarkers) != 1 || len(versions.Versions) != 1 {
		t.Fatalf("expired versioned key: %+v", versions)
	}
	_, err = head("keep/report", oldest)
	check(err) // Its age counts from when it became noncurrent.
	e.clock.Advance(24 * time.Hour)
	e.svc.Tick(ctx)
	_, err = head("keep/report", oldest)
	if code(err) != "NotFound" {
		t.Fatalf("oldest version: %v", err)
	}
	for _, version := range []*string{retained, current} {
		_, err = head("keep/report", version)
		check(err)
	}
	out, err = head("cold/report", nil)
	check(err)
	if out.StorageClass != types.StorageClassGlacier {
		t.Errorf("storage class = %s", out.StorageClass)
	}
	_, err = e.c.ListParts(ctx, &s3.ListPartsInput{Bucket: bucket, Key: aws.String("uploads/pending"), UploadId: upload.UploadId})
	if code(err) != "NoSuchUpload" {
		t.Errorf("expired multipart upload: %v", err)
	}

	e.svc.Tick(ctx)
	for _, event := range []string{"LifecycleExpiration:DeleteMarkerCreated", "LifecycleExpiration:Delete", "LifecycleTransition"} {
		count := 0
		for _, message := range e.inbox.got(queue) {
			if strings.Contains(string(message.Body), `"eventName":"`+event+`"`) {
				count++
			}
		}
		if count != 1 {
			t.Errorf("got %d %s notifications, want one", count, event)
		}
	}
	const bus = "arn:aws:events:us-east-1:000000000000:event-bus/default"
	var transitioned bool
	for _, message := range e.inbox.got(bus) {
		payload := string(message.Body)
		if strings.Contains(payload, `"detail-type":"Object Storage Class Changed"`) &&
			strings.Contains(payload, `"destination-storage-class":"GLACIER"`) {
			transitioned = true
		}
	}
	if !transitioned {
		t.Error("EventBridge did not receive the lifecycle transition")
	}
}

func TestIntelligentTieringConfigurationStorage(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	bucket, id := aws.String("tiering-settings"), aws.String("archive")
	e.bucket(t, *bucket)
	_, err := e.c.PutBucketIntelligentTieringConfiguration(ctx, &s3.PutBucketIntelligentTieringConfigurationInput{
		Bucket: bucket, Id: id,
		IntelligentTieringConfiguration: &types.IntelligentTieringConfiguration{
			Id: id, Status: types.IntelligentTieringStatusEnabled,
			Tierings: []types.Tiering{{Days: aws.Int32(90), AccessTier: types.IntelligentTieringAccessTierArchiveAccess}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.c.GetBucketIntelligentTieringConfiguration(ctx, &s3.GetBucketIntelligentTieringConfigurationInput{Bucket: bucket, Id: id})
	if err != nil {
		t.Fatal(err)
	}
	if cfg := got.IntelligentTieringConfiguration; cfg == nil || len(cfg.Tierings) != 1 || aws.ToInt32(cfg.Tierings[0].Days) != 90 {
		t.Fatalf("tiering configuration = %+v", cfg)
	}
	list, err := e.c.ListBucketIntelligentTieringConfigurations(ctx, &s3.ListBucketIntelligentTieringConfigurationsInput{Bucket: bucket})
	if err != nil || len(list.IntelligentTieringConfigurationList) != 1 || aws.ToString(list.IntelligentTieringConfigurationList[0].Id) != *id {
		t.Fatalf("tiering configurations = %+v, %v", list, err)
	}
}
