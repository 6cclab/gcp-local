package console

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/local"
)

// A cloud stand-in that echoes the path, the host and the console header
// it got.
func echoCloud(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.URL.RequestURI()+" host="+r.Host+" front="+r.Header.Get(FrontHeader))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func frontWith(gcp, aws *httptest.Server) *Front {
	state := func(srv *httptest.Server, service string) func() (*local.RunState, error) {
		return func() (*local.RunState, error) {
			if srv == nil {
				return nil, nil // not running
			}
			return &local.RunState{PID: 1, Services: []local.RunningService{{Name: service, URL: srv.URL}}}, nil
		}
	}
	return &Front{known: []Cloud{
		{Name: "gcp", Title: "GCP", Command: "stackyard gcp start", Prefix: "/_gcp-local/", state: state(gcp, "gateway"), service: "gateway"},
		{Name: "aws", Title: "AWS", Command: "stackyard aws start", Prefix: "/_aws-local/", state: state(aws, "edge"), service: "edge"},
	}}
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", path, nil)
	req.Host = "localhost:9500"
	h.ServeHTTP(rec, req)
	return rec
}

// Each cloud's pages and API go to that cloud, told the console's address.
func TestFrontForwards(t *testing.T) {
	gcp, aws := echoCloud(t), echoCloud(t)
	f := frontWith(gcp, aws)
	rec := get(f, "/_aws-local/api/v1/clouds?x=1")
	want := "/_aws-local/api/v1/clouds?x=1 host=" + strings.TrimPrefix(aws.URL, "http://") + " front=http://localhost:9500"
	if rec.Code != 200 || rec.Body.String() != want {
		t.Errorf("aws: %d %q, want %q", rec.Code, rec.Body, want)
	}
	if got := get(f, "/_gcp-local/projects/p").Body.String(); !strings.HasPrefix(got, "/_gcp-local/projects/p host="+strings.TrimPrefix(gcp.URL, "http://")) {
		t.Errorf("gcp: %q", got)
	}
}

// / opens the first running cloud's console; with none up yet it says so
// and looks again.
func TestFrontHome(t *testing.T) {
	if rec := get(frontWith(echoCloud(t), echoCloud(t)), "/"); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/_gcp-local/" {
		t.Errorf("both running: %d %v", rec.Code, rec.Header())
	}
	if rec := get(frontWith(nil, echoCloud(t)), "/"); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/_aws-local/" {
		t.Errorf("only aws: %d %v", rec.Code, rec.Header())
	}
	rec := get(frontWith(nil, nil), "/")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Refresh") == "" || !strings.Contains(rec.Body.String(), "stackyard start") {
		t.Errorf("none running: %d %v %q", rec.Code, rec.Header(), rec.Body)
	}
}

// A stopped cloud's pages say how to start it.
func TestFrontStoppedCloud(t *testing.T) {
	rec := get(frontWith(echoCloud(t), nil), "/_aws-local/accounts")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "`stackyard aws start`") {
		t.Errorf("%d %q", rec.Code, rec.Body)
	}
}

// The app's files are served by the console itself; its health answers;
// anything else isn't there.
func TestFrontOwnPaths(t *testing.T) {
	f := frontWith(nil, nil)
	if rec := get(f, AssetPrefix); rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Errorf("app: %d %v", rec.Code, rec.Header())
	}
	if rec := get(f, FrontHealthPath); rec.Code != 200 || !strings.Contains(rec.Body.String(), FrontService) {
		t.Errorf("health: %d %q", rec.Code, rec.Body)
	}
	if rec := get(f, "/_gcp-localx/"); rec.Code != http.StatusNotFound {
		t.Errorf("a look-alike prefix: %d", rec.Code)
	}
}

// A stream (github-local's job logs) reaches the browser as it's written,
// not when it ends: the cloud waits for the first line to be read before
// it finishes.
func TestFrontStreams(t *testing.T) {
	read := make(chan struct{})
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first line\n")
		w.(http.Flusher).Flush()
		<-read
		io.WriteString(w, "last line\n")
	}))
	defer cloud.Close()
	front := httptest.NewServer(frontWith(cloud, nil))
	defer front.Close()
	res, err := http.Get(front.URL + "/_gcp-local/logs")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf := make([]byte, len("first line\n"))
	if _, err := io.ReadFull(res.Body, buf); err != nil || string(buf) != "first line\n" {
		t.Fatalf("first line: %q %v", buf, err)
	}
	close(read)
	if rest, _ := io.ReadAll(res.Body); string(rest) != "last line\n" {
		t.Errorf("rest: %q", rest)
	}
}
