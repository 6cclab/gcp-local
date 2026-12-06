package s3

import (
	"net/http/httptest"
	"testing"
)

func TestAccessPointAliasFromHost(t *testing.T) {
	for host, want := range map[string]string{
		"read-data-000000000000.localhost:4566":                              "read-data-000000000000-s3alias",
		"read-data-000000000000.s3.localhost":                                "read-data-000000000000-s3alias",
		"read-data-000000000000.vpce-0a1b.s3.us-east-1.vpce.localhost:4566":  "read-data-000000000000-s3alias",
		"read-data-000000000000.s3-accesspoint.us-east-1.amazonaws.com":      "",
		"read-data-000000000000.vpce-0a1b.s3.us-east-1.vpce.example.com":     "",
		"vpce-0a1b.s3.us-east-1.vpce.localhost:4566":                         "",
		"photos.vpce-0a1b.s3.us-east-1.vpce.localhost:4566":                  "",
		"read-data-000000000000.vpce-0a1b.sqs.us-east-1.vpce.localhost:4566": "",
	} {
		if got := localAccessPointAlias(host); got != want {
			t.Errorf("%s = %q, want %q", host, got, want)
		}
	}
}

func TestTargetOfAVPCEndpointHost(t *testing.T) {
	for _, c := range []struct{ host, path, bucket, key string }{
		{"vpce-0a1b.s3.us-east-1.vpce.localhost:4566", "/photos/cat.png", "photos", "cat.png"},
		{"photos.vpce-0a1b.s3.us-east-1.vpce.localhost:4566", "/cat.png", "photos", "cat.png"},
		{"photos.s3.us-east-1.localhost:4566", "/cat.png", "photos", "cat.png"},
	} {
		r := httptest.NewRequest("GET", "http://"+c.host+c.path, nil)
		if bucket, key := target(r); bucket != c.bucket || key != c.key {
			t.Errorf("%s%s = %q, %q; want %q, %q", c.host, c.path, bucket, key, c.bucket, c.key)
		}
	}
}
