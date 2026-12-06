package storage

// Protocol details the Go client doesn't exercise (other SDKs and raw HTTP do),
// tested with plain HTTP requests.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

type rawEmulator struct {
	t   *testing.T
	svc *Service
	url string
}

func newRawEmulator(t *testing.T) *rawEmulator {
	t.Helper()
	svc, err := Open(t.TempDir(), newStepClock().Now)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.Handler())
	t.Cleanup(func() { srv.Close(); svc.Close() })
	e := &rawEmulator{t: t, svc: svc, url: srv.URL}
	if res := e.do("POST", "/storage/v1/b?project="+testProject, nil, `{"name":"raw"}`); res.code != 200 {
		t.Fatalf("create bucket: %d %s", res.code, res.body)
	}
	return e
}

type rawResponse struct {
	code   int
	header http.Header
	body   string
}

func (e *rawEmulator) do(method, path string, header map[string]string, body string) rawResponse {
	e.t.Helper()
	req, err := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return rawResponse{res.StatusCode, res.Header, string(b)}
}

func (e *rawEmulator) put(name, body string) {
	e.t.Helper()
	if res := e.do("POST", "/upload/storage/v1/b/raw/o?uploadType=media&name="+name, nil, body); res.code != 200 {
		e.t.Fatalf("upload %s: %d %s", name, res.code, res.body)
	}
}

func TestJSONErrorEnvelope(t *testing.T) {
	e := newRawEmulator(t)
	res := e.do("GET", "/storage/v1/b/missing", nil, "")
	var body struct {
		Error struct {
			Code    int
			Message string
			Errors  []struct{ Domain, Reason, Message string }
		}
	}
	if err := json.Unmarshal([]byte(res.body), &body); err != nil {
		t.Fatal(err)
	}
	if res.code != 404 || body.Error.Code != 404 || body.Error.Message != "The specified bucket does not exist." ||
		len(body.Error.Errors) != 1 || body.Error.Errors[0].Reason != "notFound" {
		t.Errorf("got %d %s", res.code, res.body)
	}

	if res := e.do("GET", "/storage/v1/b", nil, ""); res.code != 400 || !strings.Contains(res.body, "project") {
		t.Errorf("list without project: %d %s", res.code, res.body)
	}
}

func TestXMLErrorBody(t *testing.T) {
	e := newRawEmulator(t)
	res := e.do("GET", "/raw/missing.txt", nil, "")
	if res.code != 404 || !strings.Contains(res.body, "<Code>NoSuchKey</Code>") {
		t.Errorf("got %d %s", res.code, res.body)
	}
	res = e.do("GET", "/nobucket/x", nil, "")
	if res.code != 404 || !strings.Contains(res.body, "<Code>NoSuchBucket</Code>") {
		t.Errorf("got %d %s", res.code, res.body)
	}
}

func TestPatchNullDeletesMetadataKey(t *testing.T) {
	e := newRawEmulator(t)
	e.put("m", "x")
	res := e.do("PATCH", "/storage/v1/b/raw/o/m", nil, `{"metadata":{"a":"1","b":"2"}}`)
	if res.code != 200 {
		t.Fatalf("%d %s", res.code, res.body)
	}
	res = e.do("PATCH", "/storage/v1/b/raw/o/m", nil, `{"metadata":{"a":null,"c":"3"}}`)
	var obj objectResource
	json.Unmarshal([]byte(res.body), &obj)
	if res.code != 200 || len(obj.Metadata) != 2 || obj.Metadata["b"] != "2" || obj.Metadata["c"] != "3" || obj.Metageneration != "3" {
		t.Errorf("got %d %s", res.code, res.body)
	}
	res = e.do("PATCH", "/storage/v1/b/raw/o/m", nil, `{"metadata":null}`)
	var cleared objectResource
	json.Unmarshal([]byte(res.body), &cleared)
	if res.code != 200 || len(cleared.Metadata) != 0 {
		t.Errorf("clear all: %d %s", res.code, res.body)
	}
}

func startSession(t *testing.T, e *rawEmulator, name string) string {
	t.Helper()
	res := e.do("POST", "/upload/storage/v1/b/raw/o?uploadType=resumable&name="+name, map[string]string{"X-Upload-Content-Type": "text/plain"}, "")
	loc := res.header.Get("Location")
	if res.code != 200 || !strings.HasPrefix(loc, e.url+"/upload/storage/v1/b/raw/o?") {
		t.Fatalf("start session: %d %q", res.code, loc)
	}
	return strings.TrimPrefix(loc, e.url)
}

func TestResumableProtocol(t *testing.T) {
	e := newRawEmulator(t)
	session := startSession(t, e, "r.txt")

	// Without X-GUploader-No-308, an incomplete upload answers a real 308.
	res := e.do("PUT", session, map[string]string{"Content-Range": "bytes 0-4/*"}, "hello")
	if res.code != 308 || res.header.Get("Range") != "bytes=0-4" {
		t.Fatalf("first chunk: %d range %q", res.code, res.header.Get("Range"))
	}
	// With it, the same state is 200 plus an override header.
	res = e.do("PUT", session, map[string]string{"Content-Range": "bytes */*", "X-GUploader-No-308": "yes"}, "")
	if res.code != 200 || res.header.Get("X-Http-Status-Code-Override") != "308" || res.header.Get("Range") != "bytes=0-4" {
		t.Fatalf("status query: %d %v", res.code, res.header)
	}
	// A body longer than its Content-Range is rejected, and nothing is appended.
	res = e.do("PUT", session, map[string]string{"Content-Range": "bytes 5-6/*"}, " wo!")
	if res.code != 400 {
		t.Fatalf("over-long chunk: %d %s", res.code, res.body)
	}
	// A retried chunk overlapping received bytes has the overlap skipped.
	res = e.do("PUT", session, map[string]string{"Content-Range": "bytes 3-10/11"}, "lo world")
	if res.code != 200 {
		t.Fatalf("final chunk: %d %s", res.code, res.body)
	}
	var obj objectResource
	json.Unmarshal([]byte(res.body), &obj)
	if obj.Size != "11" || obj.ContentType != "text/plain" {
		t.Errorf("object %s", res.body)
	}
	if res := e.do("GET", "/raw/r.txt", nil, ""); res.body != "hello world" {
		t.Errorf("content %q", res.body)
	}
	// The session is over.
	if res := e.do("PUT", session, map[string]string{"Content-Range": "bytes */*"}, ""); res.code != 404 {
		t.Errorf("finished session: %d", res.code)
	}
}

// The Node.js client uploads in one request with "bytes 0-*/*": the body is
// the whole object, and the upload finishes when the body ends.
func TestResumableOpenEndedRange(t *testing.T) {
	e := newRawEmulator(t)
	session := startSession(t, e, "n.txt")
	res := e.do("PUT", session, map[string]string{"Content-Range": "bytes 0-*/*"}, "hello world")
	if res.code != 200 || !strings.Contains(res.body, `"size":"11"`) {
		t.Fatalf("open-ended upload: %d %s", res.code, res.body)
	}
	if res := e.do("GET", "/raw/n.txt", nil, ""); res.body != "hello world" {
		t.Errorf("content %q", res.body)
	}

	// Resumed after an interruption: the rest from byte 5, total known.
	session = startSession(t, e, "m.txt")
	e.do("PUT", session, map[string]string{"Content-Range": "bytes 0-4/*"}, "hello")
	if res := e.do("PUT", session, map[string]string{"Content-Range": "bytes 5-*/11"}, " world"); res.code != 200 {
		t.Fatalf("resumed open-ended upload: %d %s", res.code, res.body)
	}
	if res := e.do("GET", "/raw/m.txt", nil, ""); res.body != "hello world" {
		t.Errorf("content %q", res.body)
	}
}

func TestResumableRejectsGapsAndBadChecksums(t *testing.T) {
	e := newRawEmulator(t)
	session := startSession(t, e, "g.txt")
	if res := e.do("PUT", session, map[string]string{"Content-Range": "bytes 5-9/*"}, "world"); res.code != 400 {
		t.Errorf("chunk past received bytes: %d", res.code)
	}
	res := e.do("PUT", session, map[string]string{"Content-Range": "bytes 0-4/5", "X-Goog-Hash": "crc32c=AAAAAA=="}, "hello")
	if res.code != 400 || !strings.Contains(res.body, "CRC32C") {
		t.Errorf("bad final CRC32C: %d %s", res.code, res.body)
	}
	if res := e.do("GET", "/raw/g.txt", nil, ""); res.code != 404 {
		t.Errorf("object committed despite bad checksum: %d", res.code)
	}

	cancelled := startSession(t, e, "c.txt")
	if res := e.do("DELETE", cancelled, nil, ""); res.code != 499 {
		t.Errorf("cancel: %d", res.code)
	}
	if res := e.do("PUT", cancelled, map[string]string{"Content-Range": "bytes */*"}, ""); res.code != 404 {
		t.Errorf("cancelled session still open: %d", res.code)
	}
}

func TestMultipartChecksumMismatch(t *testing.T) {
	e := newRawEmulator(t)
	body := "--b\r\nContent-Type: application/json\r\n\r\n{\"name\":\"m.txt\",\"md5Hash\":\"AAAAAAAAAAAAAAAAAAAAAA==\"}\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nhello\r\n--b--\r\n"
	res := e.do("POST", "/upload/storage/v1/b/raw/o?uploadType=multipart", map[string]string{"Content-Type": "multipart/related; boundary=b"}, body)
	if res.code != 400 || !strings.Contains(res.body, "MD5") {
		t.Errorf("got %d %s", res.code, res.body)
	}
	// No temp files are left behind after a rejected upload.
	entries, _ := filepath.Glob(e.svc.stagingDir(testProject) + "/*")
	if len(entries) != 0 {
		t.Errorf("staging files left: %v", entries)
	}
}

func TestUnsupportedFeaturesSayNotImplemented(t *testing.T) {
	e := newRawEmulator(t)
	for _, path := range []string{"/storage/v1/b/raw/o/x/compose", "/raw", "/storage/v1/b/raw/o?matchGlob=*"} {
		method := "GET"
		if strings.HasSuffix(path, "compose") {
			method = "POST"
		}
		if res := e.do(method, path, nil, ""); res.code != 501 {
			t.Errorf("%s %s: %d %s", method, path, res.code, res.body)
		}
	}
}

// Terraform's google_storage_default_object_acl sets the default object ACL by
// updating the whole bucket (PUT) with defaultObjectAcl in the body.
func TestBucketUpdateReplacesACLs(t *testing.T) {
	e := newRawEmulator(t)
	res := e.do("PUT", "/storage/v1/b/raw?projection=full", nil,
		`{"acl":[{"entity":"allUsers","role":"WRITER"}],"defaultObjectAcl":[{"entity":"allUsers","role":"READER"}]}`)
	var b bucketResource
	json.Unmarshal([]byte(res.body), &b)
	if res.code != 200 || len(b.ACL) != 1 || b.ACL[0].Role != "WRITER" || len(b.DefaultObjectACL) != 1 || b.DefaultObjectACL[0].Entity != "allUsers" {
		t.Fatalf("got %d %s", res.code, res.body)
	}
	e.put("after", "x")
	if res := e.do("GET", "/storage/v1/b/raw/o/after/acl", nil, ""); !strings.Contains(res.body, `"entity":"allUsers"`) {
		t.Errorf("new object didn't get the new default ACL: %s", res.body)
	}
	if res := e.do("PATCH", "/storage/v1/b/raw", nil, `{"defaultObjectAcl":[{"entity":"allUsers","role":"WRITER"}]}`); res.code != 400 {
		t.Errorf("WRITER in a default object ACL: %d", res.code)
	}
}

// Fields gcp-local doesn't model are stored as sent and returned, so Terraform
// reads back exactly what it wrote; server-managed fields can't be set.
func TestUnmodelledFieldsRoundTrip(t *testing.T) {
	e := newRawEmulator(t)
	res := e.do("POST", "/storage/v1/b?project="+testProject, nil,
		`{"name":"extras","cors":[{"origin":["https://example.com"],"maxAgeSeconds":3600}],"website":{"mainPageSuffix":"index.html"},"etag":"spoofed","timeCreated":"1999-01-01T00:00:00Z"}`)
	if res.code != 200 {
		t.Fatalf("insert: %d %s", res.code, res.body)
	}
	var b map[string]json.RawMessage
	json.Unmarshal([]byte(e.do("GET", "/storage/v1/b/extras", nil, "").body), &b)
	if string(b["cors"]) != `[{"origin":["https://example.com"],"maxAgeSeconds":3600}]` || string(b["website"]) != `{"mainPageSuffix":"index.html"}` {
		t.Errorf("extras not returned: %v", b)
	}
	if string(b["etag"]) == `"spoofed"` || string(b["timeCreated"]) == `"1999-01-01T00:00:00Z"` {
		t.Errorf("server-managed fields taken from the client: %s %s", b["etag"], b["timeCreated"])
	}

	e.do("PATCH", "/storage/v1/b/extras", nil, `{"website":null,"logging":{"logBucket":"raw"}}`)
	b = nil
	json.Unmarshal([]byte(e.do("GET", "/storage/v1/b/extras", nil, "").body), &b)
	if _, ok := b["website"]; ok || string(b["logging"]) != `{"logBucket":"raw"}` || b["cors"] == nil {
		t.Errorf("after patch: %v", b)
	}

	body := "--b\r\nContent-Type: application/json\r\n\r\n{\"name\":\"o\",\"customTime\":\"2026-01-01T00:00:00Z\",\"storageClass\":\"NEARLINE\"}\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nhi\r\n--b--\r\n"
	if res := e.do("POST", "/upload/storage/v1/b/extras/o?uploadType=multipart", map[string]string{"Content-Type": "multipart/related; boundary=b"}, body); res.code != 200 {
		t.Fatalf("upload: %d %s", res.code, res.body)
	}
	var o map[string]json.RawMessage
	json.Unmarshal([]byte(e.do("GET", "/storage/v1/b/extras/o/o", nil, "").body), &o)
	if string(o["customTime"]) != `"2026-01-01T00:00:00Z"` || string(o["storageClass"]) != `"NEARLINE"` {
		t.Errorf("object extras: %v", o)
	}
	if res := e.do("POST", "/upload/storage/v1/b/extras/o?uploadType=media&name=plain", nil, "x"); res.code != 200 {
		t.Fatalf("media upload: %d", res.code)
	}
	o = nil
	json.Unmarshal([]byte(e.do("GET", "/storage/v1/b/extras/o/plain", nil, "").body), &o)
	if string(o["storageClass"]) != `"STANDARD"` {
		t.Errorf("default storage class: %s", o["storageClass"])
	}
}

func TestGcloudMultipartBoundary(t *testing.T) {
	e := newRawEmulator(t)
	res := e.do("POST", "/upload/storage/v1/b/raw/o?uploadType=multipart",
		map[string]string{"Content-Type": "multipart/related; boundary='===============123=='"},
		"--===============123==\r\nContent-Type: application/json\r\n\r\n{\"name\":\"app.zip\"}\r\n"+
			"--===============123==\r\nContent-Type: application/zip\r\n\r\ncontents\r\n--===============123==--\r\n")
	if res.code != http.StatusOK {
		t.Fatalf("multipart upload returned %d: %s", res.code, res.body)
	}
}
