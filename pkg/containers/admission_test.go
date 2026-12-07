package containers

import (
	"context"
	"testing"
	"time"
)

func TestAdmission(t *testing.T) {
	warm := &instance{addr: "127.0.0.1:8080", busy: 1}
	tests := []struct {
		instances        []*instance
		concurrency, max int
		index            int
		start            bool
	}{
		{nil, 1, 2, -1, true},
		{[]*instance{warm}, 2, 2, 0, false},
		{[]*instance{warm}, 1, 2, -1, true},
		{[]*instance{warm, {}}, 1, 2, -1, false},
		{[]*instance{{addr: "ready", busy: 2}, {addr: "idle"}}, 2, 2, 1, false},
		{[]*instance{{addr: "ready", busy: 2}}, 2, 1, -1, false},
		{[]*instance{warm}, 0, 0, 0, false},
	}
	for _, tt := range tests {
		if index, start := admission(tt.instances, tt.concurrency, tt.max); index != tt.index || start != tt.start {
			t.Errorf("admission(%d instances, %d concurrency, %d max) = %d, %v, want %d, %v",
				len(tt.instances), tt.concurrency, tt.max, index, start, tt.index, tt.start)
		}
	}
}

// A request's StartupTimeout lets an instance take longer to start than the
// pool's cold-start limit: a Cloud Run startup probe can wait minutes.
func TestStartupTimeout(t *testing.T) {
	slow := func(ctx context.Context) (string, func(context.Context), error) {
		select {
		case <-time.After(100 * time.Millisecond):
			return "127.0.0.1:8080", func(context.Context) {}, nil
		case <-ctx.Done():
			return "", nil, ctx.Err()
		}
	}
	for _, tt := range []struct {
		name    string
		timeout time.Duration
		ok      bool
	}{
		{"cold-start limit", 0, false},
		{"longer startup timeout", time.Second, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &Pool{ColdStart: 20 * time.Millisecond}
			err := p.Warm(t.Context(), "svc", Request{Label: "Service svc", Version: "r1", MinInstances: 1, Start: slow, StartupTimeout: tt.timeout})
			if (err == nil) != tt.ok {
				t.Fatalf("warm: %v", err)
			}
		})
	}
}
