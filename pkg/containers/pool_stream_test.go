package containers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Forward passes a container's response on as the container writes it, and
// passes on its trailers. The container holds its second chunk until the
// test has read the first, so the test passes only if each chunk is flushed.
func TestForwardStreamsAndKeepsTrailers(t *testing.T) {
	release := make(chan struct{})
	container := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-Status")
		io.WriteString(w, "one,")
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "two")
		w.Header().Set("X-Status", "late")
	}))
	defer container.Close()
	pool := &Pool{Runtime: nil}
	start := func(context.Context) (string, func(context.Context), error) {
		return container.Listener.Addr().String(), nil, nil
	}
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pool.Forward(w, r, "stream", Request{Label: "Service s", Version: "1", Start: start, Path: "/"})
	}))
	defer edge.Close()

	res, err := http.Get(edge.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	first := make([]byte, len("one,"))
	if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != "one," {
		t.Fatalf("first chunk = %q, %v", first, err)
	}
	close(release)
	rest, _ := io.ReadAll(res.Body)
	if string(rest) != "two" || res.Trailer.Get("X-Status") != "late" {
		t.Fatalf("rest = %q, trailers = %v", rest, res.Trailer)
	}
}
