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

// Pool starts and leases container instances for HTTP requests.
type Pool struct {
	Runtime Runtime
	// ColdStart caps how long a request waits for a new container to listen.
	ColdStart time.Duration

	Now   func() time.Time
	After func(time.Duration) <-chan time.Time

	mu     sync.Mutex
	groups map[string]*group
}

type group struct {
	version   string
	instances []*instance
	changed   chan struct{}
	min       int
	startup   time.Duration
	starts    int
}

type instance struct {
	addr      string
	stop      func(context.Context)
	busy      int
	idleSince time.Time
	answered  atomic.Bool
}

// Request is a request to forward to a service's container.
type Request struct {
	// Label names the service in errors: "Function hello", "Service web".
	Label string
	// Version identifies what the service runs now (an image, a revision);
	// a container started for another version is replaced.
	Version string
	// Concurrency and MaxInstances bound admission. Zero preserves legacy
	// callers' single instance with unlimited request concurrency.
	Concurrency, MaxInstances, MinInstances int
	// Start can prepare a group of containers and return its cleanup function.
	Start func(context.Context) (string, func(context.Context), error)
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
	// StartupTimeout is how long a new instance may take to start, when
	// that's longer than the pool's cold-start limit (a Cloud Run startup
	// probe's window, say).
	StartupTimeout time.Duration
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
	inst, err := p.acquire(in.Context(), key, r, false)
	if err != nil {
		if errors.Is(err, errPending) {
			http.Error(w, "The request was aborted because there was no available instance.", http.StatusTooManyRequests)
			return
		}
		if errors.Is(err, errStartupPending) {
			http.Error(w, "The request was aborted because the instance failed to start in time.", http.StatusInternalServerError)
			return
		}
		log.Printf("containers: start %s: %v", key, err)
		http.Error(w, fmt.Sprintf("%s couldn't start: %v", r.Label, err), http.StatusInternalServerError)
		return
	}
	defer p.release(key, inst)
	ctx, cancel := context.WithTimeout(in.Context(), p.coldStart()+timeout)
	defer cancel()
	addr := inst.addr

	target := "http://" + addr + r.Path
	if r.RawQuery != "" {
		target += "?" + r.RawQuery
	}
	// A new container accepts connections before the app listens, so until
	// it first answers, retry while the connection is refused or dropped, up
	// to the cold-start limit. Once it has answered, a dropped connection
	// means the app failed, and retrying could run the request twice.
	startBy := p.now().Add(p.coldStart())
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
		if inst.answered.Load() || !notListening(err) || !p.now().Before(startBy) || ctx.Err() != nil {
			http.Error(w, fmt.Sprintf("%s didn't answer: %v", r.Label, err), http.StatusBadGateway)
			return
		}
		select {
		case <-ctx.Done():
		case <-p.after(200 * time.Millisecond):
		}
	}
	inst.answered.Store(true)
	defer res.Body.Close()
	for k, v := range res.Header {
		if !hopHeader(k) {
			w.Header()[k] = v
		}
	}
	w.WriteHeader(res.StatusCode)
	copyStreaming(w, res.Body)
	// Trailers arrive after the body; pass them on for a response that has them.
	for k, v := range res.Trailer {
		w.Header()[http.TrailerPrefix+k] = v
	}
}

// copyStreaming copies body to w, flushing after each read so a container
// that streams its response (server-sent events, Lambda response streaming)
// is seen as it writes.
func copyStreaming(w http.ResponseWriter, body io.Reader) {
	flush := http.NewResponseController(w).Flush
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			flush()
		}
		if err != nil {
			return
		}
	}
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

// Unwrap lets http.ResponseController reach the underlying writer.
func (c *countingWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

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

// Count returns the active and idle instances currently in a group.
func (p *Pool) Count(key string) (active, idle int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if g := p.groups[key]; g != nil {
		for _, instance := range g.instances {
			if instance.busy > 0 {
				active++
			} else {
				idle++
			}
		}
	}
	return active, idle
}
