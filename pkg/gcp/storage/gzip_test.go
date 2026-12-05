package storage

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRewriteWithGzipBody(t *testing.T) {
	service, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	const bucket = "spark-output"
	if err := service.EnsureBucket("my-project", bucket, "EU"); err != nil {
		t.Fatal(err)
	}
	if err := service.WriteObject(bucket, "pending/result", "text/plain", strings.NewReader("42")); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	z := gzip.NewWriter(&body)
	if _, err := z.Write([]byte(`{"metadata":{"committed":"true"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/storage/v1/b/"+bucket+"/o/pending%2Fresult/rewriteTo/b/"+bucket+"/o/results%2Fpart-0", &body)
	r.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	service.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"committed":"true"`) {
		t.Fatalf("rewrite returned %d: %s", w.Code, w.Body.String())
	}
}
