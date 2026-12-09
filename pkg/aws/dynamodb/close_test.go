package dynamodb

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

// Stopping aws-local while DynamoDB Local is still starting used to leave
// its container running: Close only removed one that had answered, and the
// next start cleans up only its own state directory's leftover.
func TestCloseRemovesAContainerThatNeverAnswered(t *testing.T) {
	rt := containerstest.New()
	polled := make(chan struct{})
	var once sync.Once
	rt.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() { close(polled) })
			w.WriteHeader(http.StatusServiceUnavailable) // still starting
		})
	}
	s, err := Open(t.TempDir(), Options{Runtime: rt, Image: "dynamodb-local"})
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- s.wait(context.Background()) }()
	<-polled // the container is up and start is waiting for it to answer
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-waited; err == nil {
		t.Error("wait succeeded although DynamoDB Local never answered")
	}
	if running := rt.Running(); len(running) != 0 {
		t.Errorf("containers left running after Close: %v", running)
	}
}
