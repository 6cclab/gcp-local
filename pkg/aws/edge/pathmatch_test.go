package edge_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/edge"
)

// A path matcher routes the paths it accepts and leaves the rest to the
// service that shares their first segment.
func TestPathMatchRoutesOnlyWhatItAccepts(t *testing.T) {
	e := edge.New(nil, "us-east-1")
	reply := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, name) }
	}
	e.HandlePath(func(path string) bool { return strings.Contains(path, "/_user_request_/") }, reply("matched"))
	e.Handle("s3", reply("service"))
	for path, want := range map[string]string{
		"/restapis/abc/prod/_user_request_/x": "matched",
		"/restapis/abc/stages":                "service",
		"/bucket/key":                         "service",
	} {
		response := httptest.NewRecorder()
		e.ServeHTTP(response, httptest.NewRequest("GET", path, nil))
		if got := response.Body.String(); got != want {
			t.Errorf("%s routed to %q, want %q", path, got, want)
		}
	}
}
