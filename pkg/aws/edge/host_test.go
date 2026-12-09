package edge_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/edge"
)

func TestHostAndPathRoutingPrecedeServiceAndConsole(t *testing.T) {
	e := edge.New(nil, "us-east-1")
	reply := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, name) }
	}
	e.HandleHost(func(host string) bool { return host == "example.localhost" }, reply("host"))
	e.HandlePathPrefix("/_aws-local/example/", reply("path"))
	e.Console(reply("console"))
	e.Handle("s3", reply("service"), "example")
	for _, tt := range []struct{ host, path, want string }{
		{"Example.Localhost:4566", "/_aws-local/example/", "host"},
		{"example.localhost", "/", "host"},
		{"localhost:4566", "/_aws-local/example/", "path"},
		{"localhost:4566", "/_aws-local/other/", "console"},
		{"localhost:4566", "/", "service"},
	} {
		request := httptest.NewRequest("GET", tt.path, nil)
		request.Host = tt.host
		request.Header.Set("X-Amz-Target", "example.Operation")
		response := httptest.NewRecorder()
		e.ServeHTTP(response, request)
		if got := response.Body.String(); got != tt.want {
			t.Errorf("%s%s routed to %q, want %q", tt.host, tt.path, got, tt.want)
		}
	}
}
