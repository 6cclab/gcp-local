package s3

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestParseRange(t *testing.T) {
	cases := []struct {
		h                   string
		size                int64
		want                byteRange
		ranged, satisfiable bool
	}{
		{"bytes=0-9", 100, byteRange{0, 9}, true, true},
		{"bytes=90-", 100, byteRange{90, 99}, true, true},
		{"bytes=-10", 100, byteRange{90, 99}, true, true},
		{"bytes=-500", 100, byteRange{0, 99}, true, true},
		{"bytes=50-500", 100, byteRange{50, 99}, true, true},
		{"bytes=100-", 100, byteRange{}, true, false},
		{"bytes=5-2", 100, byteRange{}, false, false},
		{"bytes=0-1,5-6", 100, byteRange{}, false, false},
		{"items=0-1", 100, byteRange{}, false, false},
		{"", 100, byteRange{}, false, false},
	}
	for _, c := range cases {
		got, ranged, ok := parseRange(c.h, c.size)
		if got != c.want || ranged != c.ranged || ok != c.satisfiable {
			t.Errorf("parseRange(%q, %d) = %v %v %v", c.h, c.size, got, ranged, ok)
		}
	}
}

func TestOperation(t *testing.T) {
	cases := []struct {
		method, bucket, key, query string
		copySource                 bool
		want                       string
	}{
		{"GET", "", "", "", false, "ListBuckets"},
		{"PUT", "b", "", "", false, "CreateBucket"},
		{"GET", "b", "", "list-type=2&prefix=a", false, "ListObjectsV2"},
		{"GET", "b", "", "prefix=a", false, "ListObjects"},
		{"GET", "b", "", "versions", false, "ListObjectVersions"},
		{"GET", "b", "", "uploads", false, "ListMultipartUploads"},
		{"PUT", "b", "", "versioning", false, "PutBucketVersioning"},
		{"DELETE", "b", "", "cors", false, "DeleteBucketCors"},
		{"GET", "b", "", "object-lock", false, "GetBucketObjectLockConfiguration"},
		{"POST", "b", "", "delete", false, "DeleteObjects"},
		{"PUT", "b", "k", "", false, "PutObject"},
		{"PUT", "b", "k", "", true, "CopyObject"},
		{"PUT", "b", "k", "partNumber=1&uploadId=u", false, "UploadPart"},
		{"PUT", "b", "k", "partNumber=1&uploadId=u", true, "UploadPartCopy"},
		{"POST", "b", "k", "uploads", false, "CreateMultipartUpload"},
		{"POST", "b", "k", "uploadId=u", false, "CompleteMultipartUpload"},
		{"DELETE", "b", "k", "uploadId=u", false, "AbortMultipartUpload"},
		{"GET", "b", "k", "tagging", false, "GetObjectTagging"},
		{"HEAD", "b", "k", "", false, "HeadObject"},
		{"DELETE", "b", "k", "versionId=1", false, "DeleteObject"},
	}
	for _, c := range cases {
		q, _ := url.ParseQuery(c.query)
		h := http.Header{}
		if c.copySource {
			h.Set("X-Amz-Copy-Source", "src/k")
		}
		if got := operation(c.method, c.bucket, c.key, q, h); got != c.want {
			t.Errorf("%s /%s/%s?%s = %q, want %q", c.method, c.bucket, c.key, c.query, got, c.want)
		}
	}
}

func TestTarget(t *testing.T) {
	cases := []struct{ host, path, bucket, key string }{
		{"localhost:4566", "/my-bucket/a/b.txt", "my-bucket", "a/b.txt"},
		{"localhost:4566", "/my-bucket", "my-bucket", ""},
		{"localhost:4566", "/", "", ""},
		{"localhost:4566", "/b/a%20b//c%2Fd", "b", "a b//c/d"},
		{"my-bucket.s3.localhost:4566", "/a.txt", "my-bucket", "a.txt"},
		{"my-bucket.s3.us-east-1.localhost.localstack.cloud:4566", "/a.txt", "my-bucket", "a.txt"},
		{"my-bucket.localhost:4566", "/a.txt", "my-bucket", "a.txt"},
		{"localhost:4566", "/arn:aws:s3:us-east-1:111122223333:accesspoint/files/x%20y", "arn:aws:s3:us-east-1:111122223333:accesspoint/files", "x y"},
		{"localhost:4566", "/arn%3Aaws%3As3%3Aus-east-1%3A111122223333%3Aaccesspoint%2Ffiles/x%20y", "arn:aws:s3:us-east-1:111122223333:accesspoint/files", "x y"},
		{"files-111122223333.s3-accesspoint.us-east-1.amazonaws.com", "/x%20y", "arn:aws:s3:us-east-1:111122223333:accesspoint/files", "x y"},
		{"s3.localhost:4566", "/b/k", "b", "k"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", c.path, nil)
		r.Host = c.host
		b, k := target(r)
		if b != c.bucket || k != c.key {
			t.Errorf("target(%s%s) = %q %q, want %q %q", c.host, c.path, b, k, c.bucket, c.key)
		}
	}
}

func TestValidBucketName(t *testing.T) {
	for _, n := range []string{"abc", "my-bucket", "my.bucket.1", strings.Repeat("a", 63)} {
		if !validBucketName(n) {
			t.Errorf("%q should be valid", n)
		}
	}
	for _, n := range []string{"ab", "My-Bucket", "-abc", "abc-", "a..b", "192.168.1.1", "xn--abc", "abc-s3alias", strings.Repeat("a", 64), "a_b"} {
		if validBucketName(n) {
			t.Errorf("%q should be invalid", n)
		}
	}
}

func TestMatchCORS(t *testing.T) {
	rules := []corsRule{
		{AllowedOrigins: []string{"https://*.example.com"}, AllowedMethods: []string{"GET", "PUT"}, AllowedHeaders: []string{"content-*", "x-amz-*"}},
		{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}},
	}
	cases := []struct {
		origin, method string
		headers        []string
		want           int // rule index, -1 for none
	}{
		{"https://app.example.com", "PUT", []string{"Content-Type", "x-amz-date"}, 0},
		{"https://app.example.com", "PUT", []string{"authorization"}, -1},
		{"https://other.org", "GET", nil, 1},
		{"https://other.org", "PUT", nil, -1},
		{"https://app.example.com", "GET", []string{"authorization"}, -1}, // rule 1 allows no headers
	}
	for _, c := range cases {
		got := matchCORS(rules, c.origin, c.method, c.headers)
		idx := -1
		for i := range rules {
			if got == &rules[i] {
				idx = i
			}
		}
		if idx != c.want {
			t.Errorf("matchCORS(%s %s %v) = rule %d, want %d", c.origin, c.method, c.headers, idx, c.want)
		}
	}
}

func TestDestinationMatches(t *testing.T) {
	d := destination{Events: []string{"s3:ObjectCreated:*", "s3:ObjectRemoved:Delete"}}
	d.Rules = append(d.Rules, struct {
		Name  string `xml:"Name"`
		Value string `xml:"Value"`
	}{"prefix", "uploads/"}, struct {
		Name  string `xml:"Name"`
		Value string `xml:"Value"`
	}{"Suffix", ".jpg"})
	cases := []struct {
		event, key string
		want       bool
	}{
		{"ObjectCreated:Put", "uploads/a.jpg", true},
		{"ObjectCreated:CompleteMultipartUpload", "uploads/a.jpg", true},
		{"ObjectRemoved:Delete", "uploads/a.jpg", true},
		{"ObjectRemoved:DeleteMarkerCreated", "uploads/a.jpg", false},
		{"ObjectCreated:Put", "other/a.jpg", false},
		{"ObjectCreated:Put", "uploads/a.png", false},
	}
	for _, c := range cases {
		if got := d.matches(c.event, c.key); got != c.want {
			t.Errorf("matches(%s, %s) = %v", c.event, c.key, got)
		}
	}
}

func TestChunkedReader(t *testing.T) {
	signed := "5;chunk-signature=abc\r\nhello\r\n6;chunk-signature=def\r\n world\r\n0;chunk-signature=ghi\r\n\r\n"
	got, err := io.ReadAll(newChunkedReader(strings.NewReader(signed)))
	if err != nil || string(got) != "hello world" {
		t.Errorf("signed: %q %v", got, err)
	}
	trailer := "b\r\nhello world\r\n0\r\nx-amz-checksum-crc32:DUoRhQ==\r\n\r\n"
	c := newChunkedReader(strings.NewReader(trailer))
	got, err = io.ReadAll(c)
	if err != nil || string(got) != "hello world" || c.trailers["x-amz-checksum-crc32"] != "DUoRhQ==" {
		t.Errorf("trailer: %q %v %v", got, err, c.trailers)
	}
	if _, err := io.ReadAll(newChunkedReader(strings.NewReader("5\r\nhel"))); err == nil {
		t.Error("a truncated body read without an error")
	}
}

func TestChecksums(t *testing.T) {
	// Check values for "123456789" from each algorithm's catalogue entry.
	want := map[string]string{
		"CRC32":     "y/Q5Jg==",     // 0xCBF43926
		"CRC32C":    "4waSgw==",     // 0xE3069283
		"CRC64NVME": "rosUhgp5mIg=", // 0xAE8B14860A799888
	}
	for alg, w := range want {
		h := newChecksum(alg)
		h.Write([]byte("123456789"))
		if got := encodeChecksum(h); got != w {
			t.Errorf("%s = %s, want %s", alg, got, w)
		}
	}
}
