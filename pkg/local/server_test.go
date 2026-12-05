package local

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

const testHealth = "/_test/health"

func echoHandler(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body+" "+r.URL.EscapedPath())
	})
}

func get(t *testing.T, url string) string {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

func TestServeHealthAndHandlerThenStop(t *testing.T) {
	sm := NewServerManager(testHealth)
	sm.Register("storage", "127.0.0.1:0", echoHandler("storage"))
	sm.Register("pubsub", "127.0.0.1:0", echoHandler("pubsub"))
	if err := sm.Listen(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sm.Serve(ctx) }()

	storage := "http://" + sm.Addr("storage")
	if got := get(t, storage+testHealth); !strings.Contains(got, `"service":"storage"`) {
		t.Errorf("health: %s", got)
	}
	// Paths with "//" reach the handler unchanged (no ServeMux redirect).
	if got := get(t, storage+"/bucket/a//b"); got != "storage /bucket/a//b" {
		t.Errorf("handler: %q", got)
	}
	if got := get(t, "http://"+sm.Addr("pubsub")+"/x"); got != "pubsub /x" {
		t.Errorf("pubsub: %q", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if _, err := http.Get(storage + testHealth); err == nil {
		t.Error("server still answering after shutdown")
	}
}

func TestListenFailsFastOnBusyPort(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()

	sm := NewServerManager(testHealth)
	sm.Register("storage", "127.0.0.1:0", echoHandler("storage"))
	sm.Register("pubsub", busy.Addr().String(), echoHandler("pubsub"))
	err = sm.Listen()
	if err == nil || !strings.HasPrefix(err.Error(), "pubsub:") {
		t.Fatalf("got %v, want a pubsub bind error", err)
	}
	if sm.Addr("storage") != "" {
		t.Error("storage listener left open after a failed Listen")
	}
}

func TestOnShutdownEndsLongRequests(t *testing.T) {
	sm := NewServerManager(testHealth)
	release := make(chan struct{})
	entered := make(chan struct{})
	sm.Register("stream", "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release // a long-lived request, held until the hook releases it
	}))
	sm.OnShutdown("stream", func() { close(release) })
	if err := sm.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sm.Serve(ctx) }()
	go http.Get("http://" + sm.Addr("stream") + "/")
	<-entered
	cancel()
	// Without the hook, Shutdown would wait for the request until
	// ShutdownTimeout and report a deadline error.
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

// A connection that never sends a request (a browser's preconnect, an open
// console tab) doesn't hold the shutdown: net/http would count it as idle
// only after 5 seconds, so every stop with a browser around took that long.
func TestShutdownClosesConnectionsWithoutRequests(t *testing.T) {
	sm := NewServerManager(testHealth)
	sm.Register("gateway", "127.0.0.1:0", http.NotFoundHandler())
	if err := sm.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sm.Serve(ctx) }()
	conn, err := net.Dial("tcp", sm.Addr("gateway"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A request on another connection proves the server has accepted
	// connections, this one included, before the shutdown starts.
	res, err := http.Get("http://" + sm.Addr("gateway") + testHealth)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve: %v", err) // a deadline error: it waited for the silent connection
	}
	if n, err := conn.Read(make([]byte, 1)); err == nil {
		t.Errorf("the silent connection is still open (read %d bytes)", n)
	}
}
