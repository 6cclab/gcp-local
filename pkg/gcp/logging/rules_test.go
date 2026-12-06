package logging

import (
	"testing"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestParseLogName(t *testing.T) {
	for _, c := range []struct{ in, project, id, canonical string }{
		{"projects/my-project/logs/app", "my-project", "app", "projects/my-project/logs/app"},
		{"folders/1/logs/app", "folders/1", "app", "folders/1/logs/app"},
		{"projects/my-project/logs/run.googleapis.com%2Fstdout", "my-project", "run.googleapis.com/stdout", "projects/my-project/logs/run.googleapis.com%2Fstdout"},
		{"projects/my-project/logs/run.googleapis.com/stdout", "my-project", "run.googleapis.com/stdout", "projects/my-project/logs/run.googleapis.com%2Fstdout"},
	} {
		p, id, err := parseLogName(c.in)
		if err != nil || p != c.project || id != c.id || logName(p, id) != c.canonical {
			t.Errorf("%s: %s %s %v (%s)", c.in, p, id, err, logName(p, id))
		}
	}
	for _, bad := range []string{"app", "projects/my-project/logs/", "projects/my-project/logs/a%20b", "folders/../logs/app", "projects/X/logs/app"} {
		if _, _, err := parseLogName(bad); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

func TestParseDestination(t *testing.T) {
	for _, c := range []struct {
		in, kind, name string
		code           codes.Code
	}{
		{"pubsub.googleapis.com/projects/p/topics/t", "pubsub", "projects/p/topics/t", codes.OK},
		{"storage.googleapis.com/my-bucket", "storage", "my-bucket", codes.OK},
		{"bigquery.googleapis.com/projects/p/datasets/d", "bigquery", "projects/p/datasets/d", codes.OK},
		{"logging.googleapis.com/projects/my-project/locations/global/buckets/b", "bucket", "projects/my-project/locations/global/buckets/b", codes.OK},
		{"logging.googleapis.com/projects/my-project", "project", "projects/my-project", codes.OK},
		{"pubsub.googleapis.com/projects/p/topics/", "", "", codes.InvalidArgument},
		{"storage.googleapis.com/b/prefix", "", "", codes.InvalidArgument},
		{"https://example.com", "", "", codes.InvalidArgument},
	} {
		d, err := parseDestination(c.in)
		if status.Code(err) != c.code || d.kind != c.kind || d.name != c.name {
			t.Errorf("%s: %+v %v", c.in, d, err)
		}
	}
	bucket := destination{kind: "bucket", name: "projects/my-project/locations/global/buckets/b"}
	if writerIdentity("my-project", bucket) != "" || writerIdentity("my-project-two", bucket) == "" || writerIdentity("my-project", destination{kind: "pubsub"}) == "" {
		t.Error("writer identity: a bucket in the sink's own project needs none; anything else needs the service agent")
	}
}

func TestStorageObjectName(t *testing.T) {
	for _, tc := range []struct {
		id   string
		at   time.Time
		want string
	}{
		{"cloudaudit.googleapis.com/activity", time.Date(2026, 12, 3, 9, 41, 7, 0, time.FixedZone("x", 3600)),
			"cloudaudit.googleapis.com/activity/2026/12/03/08:00:00_08:59:59_S0.json"},
		{"app", time.Date(2026, 1, 1, 0, 15, 0, 0, time.FixedZone("x", 3600)),
			"app/2025/12/31/23:00:00_23:59:59_S0.json"},
	} {
		e := &loggingpb.LogEntry{Timestamp: timestamppb.New(tc.at)}
		if got := storageObjectName(tc.id, e); got != tc.want {
			t.Errorf("object name: %s, want %s", got, tc.want)
		}
	}
}
