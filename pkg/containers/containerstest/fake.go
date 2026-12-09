// Package containerstest is a fake containers.Runtime for tests: "builds"
// are recorded, and each "container" is an in-process HTTP server that
// echoes every request, with the container's environment, as JSON.
package containerstest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"

	"github.com/6cclab/stackyard/pkg/containers"
)

// Runtime is the fake. Lock Mu to read its fields while containers run.
type Runtime struct {
	// ExecFunc handles commands issued to fake Kubernetes containers.
	ExecFunc func(context.Context, containers.Container, ...string) ([]byte, error)
	Mu       sync.Mutex
	// Builds records each build's environment.
	Builds    []map[string]string
	FailBuild bool
	// Pulls records each image pulled; Missing images fail to pull. A pull
	// of an image in Hold waits until its channel is closed.
	Pulls   []string
	Missing map[string]bool
	Hold    map[string]chan struct{}
	// Started records each container started, or asked to start; StartErr,
	// when set, fails the starts it returns an error for.
	Started  []containers.Container
	StartErr func(containers.Container) error
	// Ran records each container run to completion; RunFunc, when set,
	// decides what one does (by default it prints a line and exits 0).
	Ran     []containers.Container
	RunFunc func(ctx context.Context, c containers.Container, log io.Writer) (int, error)
	// Resets is how many connections a new container drops before serving,
	// like a container whose app isn't listening yet.
	Resets int
	// Requests counts the requests containers received, by path.
	Requests map[string]int
	// Events receives each CloudEvent a container gets (later ones are
	// dropped while it's full).
	Events chan Echo
	// Handler, when set, serves every container instead of the echo. Its
	// servers accept unencrypted HTTP/2, so gRPC works too.
	Handler func(c containers.Container) http.Handler

	// GuestExecFunc supplies stdout, stderr and the exit error for a command
	// run in a container (Systems Manager's guest commands).
	GuestExecFunc func(context.Context, string, []string) ([]byte, []byte, error)

	servers map[string]*server
}

// server is a container being served.
type server struct {
	srv *httptest.Server
	c   containers.Container
}

func closeOutput(c containers.Container) {
	for _, w := range []io.Writer{c.Stdout, c.Stderr} {
		if cl, ok := w.(io.Closer); ok {
			cl.Close()
		}
	}
}

// New returns a fake with room for 10 events.
func New() *Runtime { return &Runtime{Events: make(chan Echo, 10)} }

// Echo is what a fake container answers: the request it got, and its
// image, environment and arguments.
type Echo struct {
	Image, Method, Path, Query, Body string
	Headers                          map[string]string
	Env                              map[string]string
	Args                             []string
}

func (f *Runtime) Build(_ context.Context, dir, image string, env map[string]string, log *bytes.Buffer) error {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Builds = append(f.Builds, env)
	log.WriteString("building " + image + "\n")
	if f.FailBuild {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (f *Runtime) Pull(ctx context.Context, image string, log *bytes.Buffer) error {
	f.Mu.Lock()
	hold := f.Hold[image]
	f.Mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Pulls = append(f.Pulls, image)
	if f.Missing[image] {
		log.WriteString("manifest unknown\n")
		return fmt.Errorf("pull access denied for %s, repository does not exist", image)
	}
	return nil
}

// droppingListener closes its first n connections, then accepts normally.
type droppingListener struct {
	net.Listener
	mu sync.Mutex
	n  int
}

func (l *droppingListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.mu.Lock()
		drop := l.n > 0
		l.n--
		l.mu.Unlock()
		if !drop {
			return c, nil
		}
		c.Close()
	}
}

// Start serves the container in-process. Paths /hang-up (drops the
// connection) and /fail (answers 500), and CloudEvents with ID "fail",
// simulate a failing app. It prints "started IMAGE" when it starts, and
// the bodies of requests to /print and /print-stderr.
func (f *Runtime) Start(_ context.Context, c containers.Container) (string, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Started = append(f.Started, c)
	if f.StartErr != nil {
		if err := f.StartErr(c); err != nil {
			return "", err
		}
	}
	if f.Requests == nil {
		f.Requests = map[string]int{}
	}
	args := append(append([]string{}, c.Command...), c.Args...)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h := map[string]string{}
		for k := range r.Header {
			h[k] = r.Header.Get(k)
		}
		f.Mu.Lock()
		f.Requests[r.URL.Path]++
		f.Mu.Unlock()
		if r.Header.Get("Ce-Type") != "" {
			select {
			case f.Events <- Echo{Path: r.URL.Path, Body: string(body), Headers: h}:
			default:
			}
		}
		switch {
		case r.URL.Path == "/print" && c.Stdout != nil:
			c.Stdout.Write(body)
		case r.URL.Path == "/print-stderr" && c.Stderr != nil:
			c.Stderr.Write(body)
		case r.URL.Path == "/hang-up":
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		case r.URL.Path == "/fail", r.Header.Get("Ce-Id") == "fail":
			w.WriteHeader(http.StatusInternalServerError)
		}
		json.NewEncoder(w).Encode(Echo{c.Image, r.Method, r.URL.Path, r.URL.RawQuery, string(body), h, c.Env, args})
	}))
	if f.Handler != nil {
		srv.Config.Handler = f.Handler(c)
	}
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Listener = &droppingListener{Listener: srv.Listener, n: f.Resets}
	srv.Start()
	if f.servers == nil {
		f.servers = map[string]*server{}
	}
	if old, ok := f.servers[c.Name]; ok {
		old.srv.Close()
		closeOutput(old.c)
	}
	f.servers[c.Name] = &server{srv, c}
	if c.Stdout != nil {
		fmt.Fprintf(c.Stdout, "started %s\n", c.Image)
	}
	return srv.Listener.Addr().String(), nil
}

// HostPort is the container's one address: the fake serves every port there.
func (f *Runtime) HostPort(_ context.Context, name, _ string) (string, error) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	s, ok := f.servers[name]
	if !ok {
		return "", fmt.Errorf("container %s isn't running", name)
	}
	return s.srv.Listener.Addr().String(), nil
}

func (f *Runtime) Run(ctx context.Context, c containers.Container, log io.Writer) (int, error) {
	f.Mu.Lock()
	f.Ran = append(f.Ran, c)
	run := f.RunFunc
	f.Mu.Unlock()
	// Output goes to the container's writers too, as Docker's does.
	defer closeOutput(c)
	if c.Stdout != nil {
		log = io.MultiWriter(log, c.Stdout)
	}
	if run != nil {
		return run(ctx, c, log)
	}
	fmt.Fprintf(log, "ran %s\n", c.Image)
	return 0, nil
}

func (f *Runtime) Stop(_ context.Context, name string) error {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if s, ok := f.servers[name]; ok {
		s.srv.Close()
		closeOutput(s.c)
		delete(f.servers, name)
	}
	return nil
}

func (f *Runtime) RemoveImage(context.Context, string) error { return nil }

func (f *Runtime) RemoveImages(context.Context, string) (int, error) { return 0, nil }

func (f *Runtime) StopAll(context.Context, map[string]string) error {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for name, s := range f.servers {
		s.srv.Close()
		closeOutput(s.c)
		delete(f.servers, name)
	}
	return nil
}

// Running returns the names of the containers running now.
func (f *Runtime) Running() []string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	var names []string
	for name := range f.servers {
		names = append(names, name)
	}
	return names
}

// Exec runs the fake's configured exec hook.
func (f *Runtime) Exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	stdout, _, err := f.ExecOutput(ctx, name, args...)
	return stdout, err
}

func (f *Runtime) ExecOutput(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	f.Mu.Lock()
	hook, running := f.GuestExecFunc, f.servers[name] != nil
	f.Mu.Unlock()
	if !running {
		return nil, nil, fmt.Errorf("container %s is not running", name)
	}
	if hook == nil {
		return nil, nil, nil
	}
	return hook(ctx, name, args)
}

// IsRunning reports whether a fake container is running.
func (f *Runtime) IsRunning(_ context.Context, name string) (bool, error) {
	for _, running := range f.Running() {
		if running == name {
			return true, nil
		}
	}
	return false, nil
}
