package containers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Pool keeps one container per service (a function, a Cloud Run service),
// started by its first request and replaced when its version changes.
type Pool struct {
	Runtime Runtime
	// ColdStart caps how long a request waits for a new container to listen.
	ColdStart time.Duration

	mu        sync.Mutex
	instances map[string]*instance
}

// instance is a service's running container.
type instance struct {
	mu       sync.Mutex
	version  string
	name     string // container name
	addr     string
	answered atomic.Bool // the container has answered a request
}

// Request is a request to forward to a service's container.
type Request struct {
	// Label names the service in errors: "Function hello", "Service web".
	Label string
	// Version identifies what the service runs now (an image, a revision);
	// a container started for another version is replaced.
	Version string
	// Container starts the service's container; it's called only when one
	// has to start.
	Container func(ctx context.Context) (Container, error)
	// Path and RawQuery are the URL the container sees; Header and Body are
	// sent as they are.
	Path, RawQuery string
	Header         http.Header
	Body           []byte
	// Timeout bounds the request once the container is up.
	Timeout time.Duration
	// Done, when set, is told how the request ended: the status sent (500
	// or 502 when the container couldn't start or answer), the response's
	// size, and how long it took.
	Done func(status int, size int64, latency time.Duration)
}

// Forward sends r to the service's container, starting it first if needed,
// and copies the response to w. Errors are reported to w as 500 (couldn't
// start) or 502 (didn't answer).
func (p *Pool) Forward(w http.ResponseWriter, in *http.Request, key string, r Request) {
	if r.Done != nil {
		cw := &countingWriter{ResponseWriter: w}
		w = cw
		start := time.Now()
		defer func() { r.Done(cw.status(), cw.size, time.Since(start)) }()
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = time.Minute
	}
	ctx, cancel := context.WithTimeout(in.Context(), p.coldStart()+timeout)
	defer cancel()
	inst, addr, err := p.ensureRunning(ctx, key, r)
	if err != nil {
		log.Printf("containers: start %s: %v", key, err)
		http.Error(w, fmt.Sprintf("%s couldn't start: %v", r.Label, err), http.StatusInternalServerError)
		return
	}

	target := "http://" + addr + r.Path
	if r.RawQuery != "" {
		target += "?" + r.RawQuery
	}
	// A new container accepts connections before the app listens, so until
	// it first answers, retry while the connection is refused or dropped, up
	// to the cold-start limit. Once it has answered, a dropped connection
	// means the app failed, and retrying could run the request twice.
	startBy := time.Now().Add(p.coldStart())
	var res *http.Response
	for {
		req, err := http.NewRequestWithContext(ctx, in.Method, target, bytes.NewReader(r.Body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for k, v := range r.Header {
			if !hopHeader(k) {
				req.Header[k] = v
			}
		}
		req.Header.Set("X-Forwarded-Host", in.Host)
		res, err = (&http.Client{Timeout: timeout}).Do(req)
		if err == nil {
			break
		}
		if inst.answered.Load() || !notListening(err) || time.Now().After(startBy) || ctx.Err() != nil {
			http.Error(w, fmt.Sprintf("%s didn't answer: %v", r.Label, err), http.StatusBadGateway)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	inst.answered.Store(true)
	defer res.Body.Close()
	for k, v := range res.Header {
		if !hopHeader(k) {
			w.Header()[k] = v
		}
	}
	w.WriteHeader(res.StatusCode)
	io.Copy(w, res.Body)
}

// countingWriter records a response's status and size.
type countingWriter struct {
	http.ResponseWriter
	code int
	size int64
}

func (c *countingWriter) WriteHeader(code int) {
	c.code = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *countingWriter) Write(b []byte) (int, error) {
	if c.code == 0 {
		c.code = http.StatusOK
	}
	n, err := c.ResponseWriter.Write(b)
	c.size += int64(n)
	return n, err
}

func (c *countingWriter) status() int {
	if c.code == 0 {
		return http.StatusOK
	}
	return c.code
}

func (p *Pool) coldStart() time.Duration {
	if p.ColdStart > 0 {
		return p.ColdStart
	}
	return 2 * time.Minute
}

// ensureRunning returns the service's container, starting one for r.Version
// if none runs it.
func (p *Pool) ensureRunning(ctx context.Context, key string, r Request) (*instance, string, error) {
	p.mu.Lock()
	if p.instances == nil {
		p.instances = map[string]*instance{}
	}
	inst, ok := p.instances[key]
	if !ok {
		inst = &instance{}
		p.instances[key] = inst
	}
	p.mu.Unlock()

	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.addr != "" && inst.version == r.Version {
		return inst, inst.addr, nil
	}
	c, err := r.Container(ctx)
	if err != nil {
		return nil, "", err
	}
	addr, err := p.Runtime.Start(ctx, c)
	if err != nil {
		return nil, "", err
	}
	inst.addr, inst.version, inst.name = addr, r.Version, c.Name
	inst.answered.Store(false)
	return inst, addr, nil
}

// Stop removes a service's container; its next request starts a new one.
func (p *Pool) Stop(ctx context.Context, key string) {
	p.mu.Lock()
	inst, ok := p.instances[key]
	delete(p.instances, key)
	p.mu.Unlock()
	if !ok {
		return
	}
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if inst.addr != "" {
		p.Runtime.Stop(ctx, inst.name)
		inst.addr = ""
	}
}

// Running reports whether a container serves the service now.
func (p *Pool) Running(key string) bool {
	p.mu.Lock()
	inst, ok := p.instances[key]
	p.mu.Unlock()
	if !ok || !inst.mu.TryLock() {
		return false
	}
	defer inst.mu.Unlock()
	return inst.addr != ""
}

// notListening reports whether a request failed because nothing was
// listening yet (as opposed to the app failing).
func notListening(err error) bool {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Timeout() {
		return false
	}
	var op *net.OpError
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || (errors.As(err, &op) && op.Op == "dial") ||
		// net/http's unexported errServerClosedIdle: a pooled connection the
		// container dropped.
		strings.Contains(err.Error(), "server closed idle connection")
}

func hopHeader(k string) bool {
	switch http.CanonicalHeaderKey(k) {
	case "Connection", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length":
		return true
	}
	return false
}
