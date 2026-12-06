package s3_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestIntelligentTieringMovesWithAccess(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	bucket := aws.String("tiering")
	e.bucket(t, *bucket)
	_, err := e.c.PutBucketIntelligentTieringConfiguration(ctx, &s3.PutBucketIntelligentTieringConfigurationInput{
		Bucket: bucket, Id: aws.String("cold"), IntelligentTieringConfiguration: &types.IntelligentTieringConfiguration{
			Id: aws.String("cold"), Status: types.IntelligentTieringStatusEnabled,
			Filter:   &types.IntelligentTieringFilter{Prefix: aws.String("logs/")},
			Tierings: []types.Tiering{{Days: aws.Int32(90), AccessTier: types.IntelligentTieringAccessTierArchiveAccess}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	put := func(key string) {
		t.Helper()
		_, err := e.c.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String(key), Body: strings.NewReader("data"), StorageClass: types.StorageClassIntelligentTiering})
		if err != nil {
			t.Fatal(err)
		}
	}
	get := func(key string) error {
		out, err := e.c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String(key)})
		if err == nil {
			out.Body.Close()
		}
		return err
	}
	head := func(key string) *s3.HeadObjectOutput {
		t.Helper()
		out, err := e.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: bucket, Key: aws.String(key)})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	put("logs/read")
	put("logs/idle")
	put("other/idle")
	day := 24 * time.Hour

	// A GET at 89 days moves the object back to Frequent Access, so another 89
	// days without one still leaves it readable.
	e.clock.Advance(89 * day)
	if err := get("logs/read"); err != nil {
		t.Fatal(err)
	}
	if got := head("logs/idle").ArchiveStatus; got != "" {
		t.Errorf("archive status at 89 days = %q", got)
	}
	e.clock.Advance(89 * day)
	if err := get("logs/read"); err != nil {
		t.Fatalf("object read 89 days ago: %v", err)
	}

	// Never read: archived at 90 days, and a GET is refused until restored.
	if got := head("logs/idle").ArchiveStatus; got != types.ArchiveStatusArchiveAccess {
		t.Errorf("archive status of idle object = %q, want ARCHIVE_ACCESS", got)
	}
	err = get("logs/idle")
	if code(err) != "InvalidObjectState" {
		t.Fatalf("GET of archived object = %v", err)
	}
	var state *types.InvalidObjectState
	if !errors.As(err, &state) || state.AccessTier != types.IntelligentTieringAccessTierArchiveAccess || state.StorageClass != types.StorageClassIntelligentTiering {
		t.Errorf("InvalidObjectState = %+v", state)
	}
	if err := get("other/idle"); err != nil {
		t.Errorf("an object no configuration archives: %v", err)
	}
	if _, err := e.c.CopyObject(ctx, &s3.CopyObjectInput{Bucket: bucket, Key: aws.String("copy"), CopySource: aws.String("tiering/logs/idle")}); code(err) != "InvalidObjectState" {
		t.Errorf("copy of archived object = %v", err)
	}

	if _, err := e.c.RestoreObject(ctx, &s3.RestoreObjectInput{Bucket: bucket, Key: aws.String("other/idle"), RestoreRequest: &types.RestoreRequest{Days: aws.Int32(1)}}); code(err) != "InvalidObjectState" {
		t.Errorf("restore of an object that isn't archived = %v", err)
	}
	if _, err := e.c.RestoreObject(ctx, &s3.RestoreObjectInput{Bucket: bucket, Key: aws.String("logs/idle")}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.RestoreObject(ctx, &s3.RestoreObjectInput{Bucket: bucket, Key: aws.String("logs/idle")}); code(err) != "RestoreAlreadyInProgress" {
		t.Errorf("second restore = %v", err)
	}
	if got := aws.ToString(head("logs/idle").Restore); got != `ongoing-request="true"` {
		t.Errorf("x-amz-restore while restoring = %q", got)
	}
	e.clock.Advance(11 * time.Hour)
	if code(get("logs/idle")) != "InvalidObjectState" {
		t.Error("restore finished early")
	}
	e.clock.Advance(time.Hour)
	if err := get("logs/idle"); err != nil {
		t.Fatalf("GET after restore: %v", err)
	}
	if got := head("logs/idle").ArchiveStatus; got != "" {
		t.Errorf("archive status after restore = %q", got)
	}
}

func TestGlacierRestore(t *testing.T) {
	e := start(t)
	ctx := t.Context()
	bucket := aws.String("cold-storage")
	e.bucket(t, *bucket)
	_, err := e.c.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String("old"), Body: strings.NewReader("data"), StorageClass: types.StorageClassGlacier})
	if err != nil {
		t.Fatal(err)
	}
	get := func() error {
		out, err := e.c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String("old")})
		if err == nil {
			out.Body.Close()
		}
		return err
	}
	if code(get()) != "InvalidObjectState" {
		t.Fatalf("GET of a GLACIER object = %v", get())
	}
	if _, err := e.c.RestoreObject(ctx, &s3.RestoreObjectInput{Bucket: bucket, Key: aws.String("old")}); code(err) != "MalformedXML" {
		t.Errorf("restore without Days = %v", err)
	}
	restore := &s3.RestoreObjectInput{Bucket: bucket, Key: aws.String("old"), RestoreRequest: &types.RestoreRequest{
		Days: aws.Int32(2), GlacierJobParameters: &types.GlacierJobParameters{Tier: types.TierExpedited}}}
	if _, err := e.c.RestoreObject(ctx, restore); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(5 * time.Minute)
	if err := get(); err != nil {
		t.Fatalf("GET after an expedited restore: %v", err)
	}
	head, err := e.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: bucket, Key: aws.String("old")})
	if err != nil || !strings.HasPrefix(aws.ToString(head.Restore), `ongoing-request="false", expiry-date="`) {
		t.Errorf("HEAD restore = %v, %v", head, err)
	}
	if _, err := e.c.RestoreObject(ctx, restore); err != nil {
		t.Errorf("restore of a restored object extends it: %v", err)
	}
	e.clock.Advance(3 * 24 * time.Hour)
	if code(get()) != "InvalidObjectState" {
		t.Error("the restored copy should expire")
	}
}
