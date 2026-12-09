package s3_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/s3"
)

// inbox is a fake receiver that keeps what other services send it.
type inbox struct {
	mu   sync.Mutex
	msgs map[string][]awslocal.Message
}

func (in *inbox) Receive(_ context.Context, arn string, m awslocal.Message) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.msgs[arn] = append(in.msgs[arn], m)
	return nil
}

func (in *inbox) got(arn string) []awslocal.Message {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.msgs[arn]
}

type env struct {
	st    *awstest.Stack
	c     *awss3.Client
	clock *awstest.Clock
	inbox *inbox
	svc   *s3.Service
	// targets routes S3's calls to other services; tests register fakes on it.
	targets *awslocal.Targets
}

func start(t *testing.T) *env {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	targets := awslocal.NewTargets()
	in := &inbox{msgs: map[string][]awslocal.Message{}}
	targets.Register("sqs", in)
	targets.Register("events", in)
	svc, err := s3.Open(st.StateDir, targets, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("s3", svc.Handler())
	c := awss3.NewFromConfig(st.Config(), func(o *awss3.Options) { o.UsePathStyle = true })
	return &env{st: st, c: c, clock: clock, inbox: in, svc: svc, targets: targets}
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func (e *env) bucket(t *testing.T, name string) {
	t.Helper()
	if _, err := e.c.CreateBucket(context.Background(), &awss3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) put(t *testing.T, bucket, key, body string) *awss3.PutObjectOutput {
	t.Helper()
	out, err := e.c.PutObject(context.Background(), &awss3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(body)})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBuckets(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	if _, err := e.c.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("eu-data"),
		CreateBucketConfiguration: &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraintEuWest1}}); err != nil {
		t.Fatal(err)
	}
	e.bucket(t, "us-data")
	loc, err := e.c.GetBucketLocation(ctx, &awss3.GetBucketLocationInput{Bucket: aws.String("eu-data")})
	if err != nil || loc.LocationConstraint != types.BucketLocationConstraintEuWest1 {
		t.Errorf("location = %v, %v", loc, err)
	}
	list, err := e.c.ListBuckets(ctx, &awss3.ListBucketsInput{})
	if err != nil || len(list.Buckets) != 2 || aws.ToString(list.Buckets[0].Name) != "eu-data" {
		t.Fatalf("buckets = %+v, %v", list, err)
	}
	if _, err := e.c.HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: aws.String("nope")}); err == nil {
		t.Error("HeadBucket on a missing bucket succeeded")
	}
	if _, err := e.c.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("Bad_Name")}); code(err) != "InvalidBucketName" {
		t.Errorf("bad name: %v", err)
	}
	// Bucket names are global: another account can't take one.
	other := awss3.NewFromConfig(e.st.ConfigAs("111111111111", "x", ""), func(o *awss3.Options) { o.UsePathStyle = true })
	if _, err := other.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String("us-data")}); code(err) != "BucketAlreadyExists" {
		t.Errorf("another account's name: %v", err)
	}
	e.put(t, "us-data", "x", "y")
	if _, err := e.c.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: aws.String("us-data")}); code(err) != "BucketNotEmpty" {
		t.Errorf("delete a full bucket: %v", err)
	}
}

func TestPutGetWithChecksumsAndRanges(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.bucket(t, "bkt")
	// The SDK sends a CRC32 trailer in an aws-chunked body by default.
	put, err := e.c.PutObject(ctx, &awss3.PutObjectInput{
		Bucket: aws.String("bkt"), Key: aws.String("docs/hello world.txt"), Body: strings.NewReader("hello world"),
		ContentType: aws.String("text/plain"), Metadata: map[string]string{"owner": "ana"}, CacheControl: aws.String("max-age=60"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(put.ETag) != `"5eb63bbbe01eeed093cb22bb8f5acdc3"` {
		t.Errorf("etag = %s", aws.ToString(put.ETag))
	}
	get, err := e.c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("bkt"), Key: aws.String("docs/hello world.txt"), ChecksumMode: types.ChecksumModeEnabled})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(get.Body)
	if string(data) != "hello world" || aws.ToString(get.ContentType) != "text/plain" || get.Metadata["owner"] != "ana" || aws.ToString(get.CacheControl) != "max-age=60" {
		t.Errorf("get = %q %+v", data, get)
	}
	if get.ChecksumCRC32 == nil && get.ChecksumCRC64NVME == nil {
		t.Errorf("no checksum came back with ChecksumMode on")
	}

	rng, err := e.c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("bkt"), Key: aws.String("docs/hello world.txt"), Range: aws.String("bytes=6-")})
	if err != nil {
		t.Fatal(err)
	}
	data, _ = io.ReadAll(rng.Body)
	if string(data) != "world" || aws.ToString(rng.ContentRange) != "bytes 6-10/11" {
		t.Errorf("range = %q %s", data, aws.ToString(rng.ContentRange))
	}
	if _, err := e.c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("bkt"), Key: aws.String("docs/hello world.txt"), IfMatch: aws.String(`"nope"`)}); code(err) != "PreconditionFailed" {
		t.Errorf("If-Match: %v", err)
	}
	if _, err := e.c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("bkt"), Key: aws.String("missing")}); code(err) != "NoSuchKey" {
		t.Errorf("missing key: %v", err)
	}
	if _, err := e.c.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("bkt"), Key: aws.String("docs/hello world.txt"), Body: strings.NewReader("x"), IfNoneMatch: aws.String("*")}); code(err) != "PreconditionFailed" {
		t.Errorf("If-None-Match: * on an existing key: %v", err)
	}
	for _, alg := range []types.ChecksumAlgorithm{types.ChecksumAlgorithmSha256, types.ChecksumAlgorithmCrc32c, types.ChecksumAlgorithmCrc64nvme} {
		if _, err := e.c.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("bkt"), Key: aws.String("sum-" + string(alg)), Body: strings.NewReader("data"), ChecksumAlgorithm: alg}); err != nil {
			t.Errorf("put with %s: %v", alg, err)
		}
	}
}

func TestListCopyDeleteAndTags(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.bucket(t, "bkt")
	for _, k := range []string{"a.txt", "dir/one.txt", "dir/two.txt", "dir/sub/three.txt", "z.txt"} {
		e.put(t, "bkt", k, k)
	}
	list, err := e.c.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: aws.String("bkt"), Delimiter: aws.String("/")})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Contents) != 2 || len(list.CommonPrefixes) != 1 || aws.ToString(list.CommonPrefixes[0].Prefix) != "dir/" {
		t.Errorf("top level = %d keys, prefixes %v", len(list.Contents), list.CommonPrefixes)
	}
	var keys []string
	pages := awss3.NewListObjectsV2Paginator(e.c, &awss3.ListObjectsV2Input{Bucket: aws.String("bkt"), MaxKeys: aws.Int32(2)})
	for pages.HasMorePages() {
		p, err := pages.NextPage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range p.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	if strings.Join(keys, ",") != "a.txt,dir/one.txt,dir/sub/three.txt,dir/two.txt,z.txt" {
		t.Errorf("paged keys = %v", keys)
	}

	if _, err := e.c.CopyObject(ctx, &awss3.CopyObjectInput{Bucket: aws.String("bkt"), Key: aws.String("copy.txt"), CopySource: aws.String("bkt/dir/one.txt"),
		MetadataDirective: types.MetadataDirectiveReplace, ContentType: aws.String("text/markdown")}); err != nil {
		t.Fatal(err)
	}
	head, err := e.c.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String("bkt"), Key: aws.String("copy.txt")})
	if err != nil || aws.ToString(head.ContentType) != "text/markdown" || aws.ToInt64(head.ContentLength) != int64(len("dir/one.txt")) {
		t.Errorf("copy = %+v, %v", head, err)
	}
	if _, err := e.c.CopyObject(ctx, &awss3.CopyObjectInput{Bucket: aws.String("bkt"), Key: aws.String("a.txt"), CopySource: aws.String("bkt/a.txt")}); code(err) != "InvalidRequest" {
		t.Errorf("copy onto itself unchanged: %v", err)
	}

	if _, err := e.c.PutObjectTagging(ctx, &awss3.PutObjectTaggingInput{Bucket: aws.String("bkt"), Key: aws.String("a.txt"),
		Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("env"), Value: aws.String("dev")}}}}); err != nil {
		t.Fatal(err)
	}
	tags, err := e.c.GetObjectTagging(ctx, &awss3.GetObjectTaggingInput{Bucket: aws.String("bkt"), Key: aws.String("a.txt")})
	if err != nil || len(tags.TagSet) != 1 || aws.ToString(tags.TagSet[0].Value) != "dev" {
		t.Errorf("tags = %+v, %v", tags, err)
	}

	del, err := e.c.DeleteObjects(ctx, &awss3.DeleteObjectsInput{Bucket: aws.String("bkt"), Delete: &types.Delete{Objects: []types.ObjectIdentifier{
		{Key: aws.String("a.txt")}, {Key: aws.String("z.txt")}, {Key: aws.String("never-existed")},
	}}})
	if err != nil || len(del.Deleted) != 3 {
		t.Fatalf("batch delete = %+v, %v", del, err)
	}
	list, _ = e.c.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: aws.String("bkt")})
	if aws.ToInt32(list.KeyCount) != 4 {
		t.Errorf("after delete: %d keys", aws.ToInt32(list.KeyCount))
	}
}

func TestVersioning(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.bucket(t, "ver")
	if _, err := e.c.PutBucketVersioning(ctx, &awss3.PutBucketVersioningInput{Bucket: aws.String("ver"),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	v1 := e.put(t, "ver", "k", "one")
	v2 := e.put(t, "ver", "k", "two")
	if aws.ToString(v1.VersionId) == "" || aws.ToString(v1.VersionId) == aws.ToString(v2.VersionId) {
		t.Fatalf("version ids %s %s", aws.ToString(v1.VersionId), aws.ToString(v2.VersionId))
	}
	old, err := e.c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("ver"), Key: aws.String("k"), VersionId: v1.VersionId})
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(old.Body); string(data) != "one" {
		t.Errorf("v1 = %q", data)
	}
	del, err := e.c.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("ver"), Key: aws.String("k")})
	if err != nil || !aws.ToBool(del.DeleteMarker) {
		t.Fatalf("delete = %+v, %v", del, err)
	}
	if _, err := e.c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("ver"), Key: aws.String("k")}); code(err) != "NoSuchKey" {
		t.Errorf("get after delete marker: %v", err)
	}
	vs, err := e.c.ListObjectVersions(ctx, &awss3.ListObjectVersionsInput{Bucket: aws.String("ver")})
	if err != nil || len(vs.Versions) != 2 || len(vs.DeleteMarkers) != 1 || !aws.ToBool(vs.DeleteMarkers[0].IsLatest) {
		t.Fatalf("versions = %+v, %v", vs, err)
	}
	// Removing the delete marker brings v2 back.
	if _, err := e.c.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String("ver"), Key: aws.String("k"), VersionId: del.VersionId}); err != nil {
		t.Fatal(err)
	}
	cur, err := e.c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("ver"), Key: aws.String("k")})
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(cur.Body); string(data) != "two" {
		t.Errorf("after removing the marker = %q", data)
	}
}

func TestMultipartUpload(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.bucket(t, "big")
	data := bytes.Repeat([]byte("0123456789abcdef"), (12<<20)/16) // 12 MiB: three 5 MiB parts
	up := manager.NewUploader(e.c, func(u *manager.Uploader) { u.PartSize = 5 << 20; u.Concurrency = 2 })
	out, err := up.Upload(ctx, &awss3.PutObjectInput{Bucket: aws.String("big"), Key: aws.String("blob.bin"), Body: bytes.NewReader(data)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(aws.ToString(out.ETag), `-3"`) {
		t.Errorf("multipart etag = %s", aws.ToString(out.ETag))
	}
	get, err := e.c.GetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("big"), Key: aws.String("blob.bin")})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(get.Body)
	if !bytes.Equal(got, data) {
		t.Errorf("downloaded %d bytes, want %d", len(got), len(data))
	}
	ups, err := e.c.ListMultipartUploads(ctx, &awss3.ListMultipartUploadsInput{Bucket: aws.String("big")})
	if err != nil || len(ups.Uploads) != 0 {
		t.Errorf("uploads left = %+v, %v", ups, err)
	}

	// A part under 5 MiB that isn't the last is refused.
	c, err := e.c.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{Bucket: aws.String("big"), Key: aws.String("small")})
	if err != nil {
		t.Fatal(err)
	}
	var parts []types.CompletedPart
	for i := int32(1); i <= 2; i++ {
		p, err := e.c.UploadPart(ctx, &awss3.UploadPartInput{Bucket: aws.String("big"), Key: aws.String("small"), UploadId: c.UploadId, PartNumber: aws.Int32(i), Body: strings.NewReader("tiny")})
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(i), ETag: p.ETag, ChecksumCRC32: p.ChecksumCRC32})
	}
	_, err = e.c.CompleteMultipartUpload(ctx, &awss3.CompleteMultipartUploadInput{Bucket: aws.String("big"), Key: aws.String("small"), UploadId: c.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
	if code(err) != "EntityTooSmall" {
		t.Errorf("small parts: %v", err)
	}
	if _, err := e.c.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: aws.String("big"), Key: aws.String("small"), UploadId: c.UploadId}); err != nil {
		t.Fatal(err)
	}
}

func TestPresignedURLsExpireOnTheServiceClock(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.bucket(t, "pre")
	e.put(t, "pre", "file.txt", "shared")
	// The SDK signs with the real clock; move the service clock to it so
	// the URL starts out valid.
	presigner := awss3.NewPresignClient(e.c)
	req, err := presigner.PresignGetObject(ctx, &awss3.GetObjectInput{Bucket: aws.String("pre"), Key: aws.String("file.txt")}, awss3.WithPresignExpires(15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(time.Until(e.clock.Now()) * -1)
	res, err := http.Get(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(body) != "shared" {
		t.Errorf("presigned GET = %d %q", res.StatusCode, body)
	}
	e.clock.Advance(16 * time.Minute)
	res, err = http.Get(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 403 || !strings.Contains(string(body), "Request has expired") {
		t.Errorf("expired presigned GET = %d %s", res.StatusCode, body)
	}
}

func TestBucketSettingsRoundTrip(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.bucket(t, "set")
	if _, err := e.c.GetBucketPolicy(ctx, &awss3.GetBucketPolicyInput{Bucket: aws.String("set")}); code(err) != "NoSuchBucketPolicy" {
		t.Errorf("missing policy: %v", err)
	}
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::set/*"}]}`
	if _, err := e.c.PutBucketPolicy(ctx, &awss3.PutBucketPolicyInput{Bucket: aws.String("set"), Policy: aws.String(policy)}); err != nil {
		t.Fatal(err)
	}
	got, err := e.c.GetBucketPolicy(ctx, &awss3.GetBucketPolicyInput{Bucket: aws.String("set")})
	if err != nil || aws.ToString(got.Policy) != policy {
		t.Errorf("policy = %v, %v", got, err)
	}
	if _, err := e.c.PutBucketCors(ctx, &awss3.PutBucketCorsInput{Bucket: aws.String("set"), CORSConfiguration: &types.CORSConfiguration{
		CORSRules: []types.CORSRule{{AllowedMethods: []string{"GET", "PUT"}, AllowedOrigins: []string{"https://app.example.com"}, AllowedHeaders: []string{"*"}, MaxAgeSeconds: aws.Int32(600)}},
	}}); err != nil {
		t.Fatal(err)
	}
	cors, err := e.c.GetBucketCors(ctx, &awss3.GetBucketCorsInput{Bucket: aws.String("set")})
	if err != nil || len(cors.CORSRules) != 1 || aws.ToInt32(cors.CORSRules[0].MaxAgeSeconds) != 600 {
		t.Errorf("cors = %+v, %v", cors, err)
	}
	enc, err := e.c.GetBucketEncryption(ctx, &awss3.GetBucketEncryptionInput{Bucket: aws.String("set")})
	if err != nil || enc.ServerSideEncryptionConfiguration.Rules[0].ApplyServerSideEncryptionByDefault.SSEAlgorithm != types.ServerSideEncryptionAes256 {
		t.Errorf("default encryption = %+v, %v", enc, err)
	}

	// A browser preflight is answered from the CORS rules.
	r, _ := http.NewRequest("OPTIONS", e.st.URL+"/set/file.txt", nil)
	r.Header.Set("Origin", "https://app.example.com")
	r.Header.Set("Access-Control-Request-Method", "PUT")
	r.Header.Set("Access-Control-Request-Headers", "content-type")
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Errorf("preflight = %d %v", res.StatusCode, res.Header)
	}
}

func TestNotifications(t *testing.T) {
	e := start(t)
	ctx := context.Background()
	e.bucket(t, "note")
	queue := "arn:aws:sqs:us-east-1:000000000000:uploads"
	if _, err := e.c.PutBucketNotificationConfiguration(ctx, &awss3.PutBucketNotificationConfigurationInput{Bucket: aws.String("note"),
		NotificationConfiguration: &types.NotificationConfiguration{
			QueueConfigurations: []types.QueueConfiguration{{QueueArn: aws.String(queue), Events: []types.Event{"s3:ObjectCreated:*"},
				Filter: &types.NotificationConfigurationFilter{Key: &types.S3KeyFilter{FilterRules: []types.FilterRule{{Name: types.FilterRuleNamePrefix, Value: aws.String("in/")}}}}}},
			EventBridgeConfiguration: &types.EventBridgeConfiguration{},
		}}); err != nil {
		t.Fatal(err)
	}
	if msgs := e.inbox.got(queue); len(msgs) != 1 || !strings.Contains(string(msgs[0].Body), "s3:TestEvent") {
		t.Fatalf("test event = %v", msgs)
	}
	e.put(t, "note", "in/photo 1.jpg", "jpeg")
	e.put(t, "note", "out/skip.jpg", "jpeg")
	msgs := e.inbox.got(queue)
	if len(msgs) != 2 {
		t.Fatalf("queue got %d messages, want the test event and one upload", len(msgs))
	}
	var ev struct {
		Records []struct {
			EventName string `json:"eventName"`
			S3        struct {
				Bucket struct{ Name string } `json:"bucket"`
				Object struct {
					Key  string `json:"key"`
					Size int64  `json:"size"`
				} `json:"object"`
			} `json:"s3"`
		}
	}
	if err := json.Unmarshal(msgs[1].Body, &ev); err != nil || len(ev.Records) != 1 {
		t.Fatalf("event %s: %v", msgs[1].Body, err)
	}
	r := ev.Records[0]
	if r.EventName != "ObjectCreated:Put" || r.S3.Bucket.Name != "note" || r.S3.Object.Key != "in/photo+1.jpg" || r.S3.Object.Size != 4 {
		t.Errorf("record = %+v", r)
	}
	bus := "arn:aws:events:us-east-1:000000000000:event-bus/default"
	if got := e.inbox.got(bus); len(got) != 2 || !strings.Contains(string(got[0].Body), `"detail-type":"Object Created"`) {
		t.Errorf("EventBridge got %d events: %v", len(got), got)
	}
}
