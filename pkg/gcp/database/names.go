package database

import (
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// namespacePattern is what a database name can be. It's also what keeps a
// name safe to use as a file name.
var namespacePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// hostSuffixes are the domains whose first label names the database
// (NAME.firebaseio.com, and NAME.localhost for a local client).
var hostSuffixes = []string{".localhost", ".firebaseio.com", ".firebasedatabase.app"}

// namespaceOf is the database a request is for: the ns query parameter, or
// the first label of the Host. It returns "" when the request names none.
func namespaceOf(r *http.Request) string {
	if ns := r.URL.Query().Get("ns"); ns != "" {
		return ns
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	for _, suffix := range hostSuffixes {
		if label, ok := strings.CutSuffix(host, suffix); ok && label != "" && !strings.Contains(label, ".") {
			return label
		}
	}
	return ""
}

// isWebSocket reports whether r asks to upgrade to a WebSocket.
func isWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// isWrite reports whether a request can change data: anything but a read.
// A WebSocket's frames can too, but they aren't seen; see tracker.
func isWrite(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// tracker knows which databases have been used, and which are due to be
// saved. A database is due once it has been dirty for the delay (so steady
// writes still save every delay), and while a WebSocket is open on it, since
// a client's writes over a WebSocket can't be told from its reads.
type tracker struct {
	now   func() time.Time
	delay time.Duration

	mu    sync.Mutex
	seen  map[string]bool
	dirty map[string]time.Time // database -> when it first became dirty
	live  map[string]int       // database -> open WebSockets
}

func newTracker(now func() time.Time, delay time.Duration) *tracker {
	return &tracker{now: now, delay: delay, seen: map[string]bool{}, dirty: map[string]time.Time{}, live: map[string]int{}}
}

// touch records a request for a database. It reports whether the database
// is new.
func (t *tracker) touch(ns string, write bool) (isNew bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	isNew = !t.seen[ns]
	t.seen[ns] = true
	if write {
		t.markLocked(ns)
	}
	return isNew
}

func (t *tracker) markLocked(ns string) {
	if _, ok := t.dirty[ns]; !ok {
		t.dirty[ns] = t.now()
	}
}

// open records a WebSocket opening on a database; the returned function
// records it closing, which makes the database dirty.
func (t *tracker) open(ns string) (closed func()) {
	t.touch(ns, false)
	t.mu.Lock()
	t.live[ns]++
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.live[ns]--; t.live[ns] <= 0 {
			delete(t.live, ns)
		}
		t.markLocked(ns)
	}
}

// due returns the databases to save now, in order, and clears their dirty
// marks. A database that can't be saved goes back with touch.
func (t *tracker) due() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	var out []string
	for ns, since := range t.dirty {
		if now.Sub(since) >= t.delay {
			out = append(out, ns)
			delete(t.dirty, ns)
		}
	}
	for ns := range t.live {
		if !contains(out, ns) {
			out = append(out, ns)
		}
		delete(t.dirty, ns)
	}
	sort.Strings(out)
	return out
}

// all returns every database seen.
func (t *tracker) all() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.seen))
	for ns := range t.seen {
		out = append(out, ns)
	}
	sort.Strings(out)
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
