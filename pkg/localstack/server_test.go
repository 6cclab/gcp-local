package localstack

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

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
	sm := NewServerManager()
	sm.Register("storage", "127.0.0.1:0", echoHandler("storage"))
	sm.Register("pubsub", "127.0.0.1:0", echoHandler("pubsub"))
	if err := sm.Listen(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sm.Serve(ctx) }()

	storage := "http://" + sm.Addr("storage")
	if got := get(t, storage+HealthPath); !strings.Contains(got, `"service":"storage"`) {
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
	if _, err := http.Get(storage + HealthPath); err == nil {
		t.Error("server still answering after shutdown")
	}
}

func TestListenFailsFastOnBusyPort(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()

	sm := NewServerManager()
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
	sm := NewServerManager()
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
