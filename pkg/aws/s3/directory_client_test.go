package s3_test

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// edgeClient is an HTTP client that sends every request to the test edge,
// whatever host it names, so virtual-hosted and zonal endpoint hosts work.
func (e *env) edgeClient(t *testing.T) *http.Client {
	t.Helper()
	u, err := url.Parse(e.st.URL)
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	}
	// An https URL (ARN buckets name the real amazonaws.com hosts) reaches the
	// edge as plain HTTP.
	transport := &http.Transport{DialContext: dial, DialTLSContext: dial}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func TestDirectoryBuckets(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	cfg := e.st.Config()
	edge := e.edgeClient(t)
	// The SDK asks for a session by itself for a directory bucket, and signs
	// the requests that follow as s3express.
	var sessions atomic.Int32
	cfg.HTTPClient = countingClient{edge, func(r *http.Request) {
		if r.URL.Query().Has("session") {
			sessions.Add(1)
		}
	}}
	c := s3.NewFromConfig(cfg)
	name := aws.String("photos--use1-az4--x-s3")
	_, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: name, CreateBucketConfiguration: &types.CreateBucketConfiguration{
		Location: &types.LocationInfo{Name: aws.String("use1-az4"), Type: types.LocationTypeAvailabilityZone},
		Bucket:   &types.BucketInfo{DataRedundancy: types.DataRedundancySingleAvailabilityZone, Type: types.BucketTypeDirectory},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: name, CreateBucketConfiguration: &types.CreateBucketConfiguration{
		Location: &types.LocationInfo{Name: aws.String("use1-az4"), Type: types.LocationTypeAvailabilityZone},
		Bucket:   &types.BucketInfo{DataRedundancy: types.DataRedundancySingleAvailabilityZone, Type: types.BucketTypeDirectory},
	}}); code(err) != "BucketAlreadyOwnedByYou" {
		t.Errorf("second create = %v", err)
	}
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("wrong--use1-az4--x-s3"), CreateBucketConfiguration: &types.CreateBucketConfiguration{
		Location: &types.LocationInfo{Name: aws.String("use1-az5"), Type: types.LocationTypeAvailabilityZone},
		Bucket:   &types.BucketInfo{DataRedundancy: types.DataRedundancySingleAvailabilityZone, Type: types.BucketTypeDirectory},
	}}); code(err) != "InvalidArgument" {
		t.Errorf("create with another zone = %v", err)
	}
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("plain--use1-az4--x-s3")}); code(err) != "InvalidBucketName" {
		t.Errorf("a general purpose create with a directory name = %v", err)
	}

	bucketHead, err := c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: name})
	if err != nil || aws.ToString(bucketHead.BucketLocationName) != "use1-az4" || bucketHead.BucketLocationType != types.LocationTypeAvailabilityZone {
		t.Errorf("HeadBucket = %+v, %v", bucketHead, err)
	}
	// ListDirectoryBuckets has no bucket to open a session for.
	plain := s3.NewFromConfig(cfg, func(o *s3.Options) { o.DisableS3ExpressSessionAuth = aws.Bool(true) })
	list, err := plain.ListDirectoryBuckets(ctx, &s3.ListDirectoryBucketsInput{})
	if err != nil || len(list.Buckets) != 1 || aws.ToString(list.Buckets[0].Name) != *name {
		t.Fatalf("directory buckets = %+v, %v", list, err)
	}
	general, err := c.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil || len(general.Buckets) != 0 {
		t.Errorf("ListBuckets shows directory buckets: %+v, %v", general, err)
	}

	for _, key := range []string{"2026/a.jpg", "2026/b.jpg", "2027/c.jpg", "root.txt"} {
		if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: name, Key: aws.String(key), Body: strings.NewReader(key)}); err != nil {
			t.Fatal(err)
		}
	}
	if sessions.Load() == 0 {
		t.Error("the SDK never called CreateSession")
	}
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: name, Key: aws.String("root.txt")})
	if err != nil || head.StorageClass != types.StorageClassExpressOnezone {
		t.Fatalf("HEAD = %+v, %v; want EXPRESS_ONEZONE", head, err)
	}
	dirs, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: name, Delimiter: aws.String("/")})
	if err != nil || len(dirs.CommonPrefixes) != 2 || len(dirs.Contents) != 1 {
		t.Fatalf("listing with / = %+v, %v", dirs, err)
	}
	in, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: name, Prefix: aws.String("2026/"), Delimiter: aws.String("/")})
	if err != nil || len(in.Contents) != 2 {
		t.Fatalf("listing 2026/ = %+v, %v", in, err)
	}
	if _, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: name, Prefix: aws.String("2026")}); code(err) != "InvalidArgument" {
		t.Errorf("a prefix without a trailing / = %v", err)
	}
	if _, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: name, Delimiter: aws.String("-")}); code(err) != "InvalidArgument" {
		t.Errorf("a - delimiter = %v", err)
	}
	if _, err := c.ListObjects(ctx, &s3.ListObjectsInput{Bucket: name}); code(err) != "NotImplemented" {
		t.Errorf("ListObjects = %v", err)
	}
	if _, err := c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: name, VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); code(err) != "NotImplemented" {
		t.Errorf("versioning = %v", err)
	}
	if _, err := c.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{Bucket: name, Key: aws.String("root.txt"), Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("a"), Value: aws.String("b")}}}}); code(err) != "NotImplemented" {
		t.Errorf("object tagging = %v", err)
	}

	if _, err := c.CopyObject(ctx, &s3.CopyObjectInput{Bucket: name, Key: aws.String("copy.txt"), CopySource: aws.String(*name + "/root.txt")}); err != nil {
		t.Errorf("copy within a directory bucket: %v", err)
	}
	e.bucket(t, "general")
	if _, err := c.CopyObject(ctx, &s3.CopyObjectInput{Bucket: name, Key: aws.String("from-general"), CopySource: aws.String("general/x")}); code(err) != "InvalidRequest" {
		t.Errorf("copy from a general purpose bucket = %v", err)
	}
	out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: name, Key: aws.String("copy.txt")})
	if err != nil {
		t.Fatal(err)
	}
	out.Body.Close()
}

type countingClient struct {
	next *http.Client
	see  func(*http.Request)
}

func (c countingClient) Do(r *http.Request) (*http.Response, error) {
	c.see(r)
	return c.next.Do(r)
}
