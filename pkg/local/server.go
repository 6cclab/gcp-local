// Package local holds what gcp-local and aws-local share to run their
// servers and keep their state: the server manager, the run state file, the
// guard that keeps clients on this machine, and SQLite state databases.
package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// Health is the health path's response. PID lets `stop` confirm a pid file
// still points at the tool before signalling it.
type Health struct {
	Service string `json:"service"`
	Status  string `json:"status"`
	PID     int    `json:"pid"`
}

// ShutdownTimeout bounds how long Serve waits for in-flight requests on shutdown.
const ShutdownTimeout = 5 * time.Second

type managedServer struct {
	name     string
	addr     string
	server   *http.Server
	listener net.Listener

	// fresh are the connections that haven't started a request yet.
	// Shutdown closes them at once: net/http counts one as idle only after
	// 5 seconds, so a browser's preconnect would hold every stop that long.
	fresh sync.Map // net.Conn -> struct{}
}

func (s *managedServer) connState(c net.Conn, state http.ConnState) {
	if state == http.StateNew {
		s.fresh.Store(c, struct{}{})
	} else {
		s.fresh.Delete(c)
	}
}

func (s *managedServer) closeFresh() {
	s.fresh.Range(func(c, _ any) bool {
		c.(net.Conn).Close()
		return true
	})
}

// ServerManager coordinates the lifecycle of all per-service HTTP servers.
// Call Register for each service, then Listen, then Serve.
type ServerManager struct {
	mu         sync.Mutex
	servers    []*managedServer
	healthPath string
}

// NewServerManager creates an empty manager whose servers answer health
// checks at healthPath (each tool has its own).
func NewServerManager(healthPath string) *ServerManager {
	return &ServerManager{healthPath: healthPath}
}

// Register adds a service to be served on addr.
func (sm *ServerManager) Register(name, addr string, handler http.Handler) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	// Unencrypted HTTP/2 lets gRPC clients (Pub/Sub's, for one) connect
	// without TLS; HTTP/1 clients are unaffected.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	s := &managedServer{
		name: name,
		addr: addr,
		server: &http.Server{
			Handler:           withHealth(sm.healthPath, name, handler),
			ReadHeaderTimeout: 10 * time.Second,
			Protocols:         protocols,
		},
	}
	s.server.ConnState = s.connState
	sm.servers = append(sm.servers, s)
}

// OnShutdown registers f to run when the named service starts shutting down,
// to end long-lived requests (streams, long polls) that would otherwise hold
// the shutdown until ShutdownTimeout.
func (sm *ServerManager) OnShutdown(name string, f func()) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for _, s := range sm.servers {
		if s.name == name {
			s.server.RegisterOnShutdown(f)
		}
	}
}

// withHealth answers the health path and passes everything else to next. It doesn't use
// http.ServeMux, which would redirect paths with "//" or "..": those are valid
// object names in Cloud Storage.
func withHealth(path, name string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == path {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Health{Service: name, Status: "ok", PID: os.Getpid()})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Listen binds every registered server. If any port can't be bound, it closes the
// ones already bound and returns the error, so nothing is served half-started.
func (sm *ServerManager) Listen() error {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for i, s := range sm.servers {
		ln, err := net.Listen("tcp", s.addr)
		if err != nil {
			for _, prev := range sm.servers[:i] {
				prev.listener.Close()
				prev.listener = nil
			}
			return fmt.Errorf("%s: %w", s.name, err)
		}
		s.listener = ln
	}
	return nil
}

// WrapListener replaces the listener used by a service after Listen and before Serve.
func (sm *ServerManager) WrapListener(name string, wrap func(net.Listener) net.Listener) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for _, s := range sm.servers {
		if s.name == name && s.listener != nil {
			s.listener = wrap(s.listener)
			return
		}
	}
}

// Addr returns the bound address of a service, after Listen.
func (sm *ServerManager) Addr(name string) string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for _, s := range sm.servers {
		if s.name == name && s.listener != nil {
			return s.listener.Addr().String()
		}
	}
	return ""
}

// Serve runs every server until ctx is cancelled or one of them fails, then shuts
// them all down. It returns the first server failure, or nil on a clean stop.
func (sm *ServerManager) Serve(ctx context.Context) error {
	sm.mu.Lock()
	servers := append([]*managedServer(nil), sm.servers...)
	sm.mu.Unlock()

	errCh := make(chan error, len(servers))
	for _, s := range servers {
		if s.listener == nil {
			return fmt.Errorf("%s: Serve called before Listen", s.name)
		}
		go func(s *managedServer) {
			if err := s.server.Serve(s.listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("%s: %w", s.name, err)
			}
		}(s)
	}

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errCh:
		log.Printf("stopping all services: %v", serveErr)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), ShutdownTimeout)
	defer cancel()
	var wg sync.WaitGroup
	shutdownErrs := make([]error, len(servers))
	for i, s := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.server.RegisterOnShutdown(s.closeFresh)
			if err := s.server.Shutdown(shutdownCtx); err != nil {
				shutdownErrs[i] = fmt.Errorf("shutdown %s: %w", s.name, err)
			}
		}()
	}
	wg.Wait()

	return errors.Join(append([]error{serveErr}, shutdownErrs...)...)
}
