package database

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestNamespaceOf(t *testing.T) {
	for _, c := range []struct{ url, host, want string }{
		{"/a.json?ns=my-db", "localhost:9028", "my-db"},
		{"/a.json?ns=my-db", "other.firebaseio.com", "my-db"}, // the query wins
		{"/.ws?ns=my-db&v=5", "127.0.0.1:9028", "my-db"},
		{"/a.json", "my-db.localhost:9028", "my-db"},
		{"/a.json", "My-DB.firebaseio.com", "my-db"},
		{"/a.json", "my-db.firebasedatabase.app", "my-db"},
		{"/a.json", "localhost:9028", ""},
		{"/a.json", "127.0.0.1:9028", ""},
		{"/a.json", "a.b.firebaseio.com", ""}, // not a database name
		{"/a.json", "firebaseio.com", ""},
		{"/a.json", "example.com", ""},
	} {
		r := httptest.NewRequest("GET", c.url, nil)
		r.Host = c.host
		if got := namespaceOf(r); got != c.want {
			t.Errorf("%s at %s: got %q, want %q", c.url, c.host, got, c.want)
		}
	}
}

func TestNamespacePattern(t *testing.T) {
	for name, ok := range map[string]bool{
		"my-project": true, "db_1": true, "a": true,
		"": false, "../x": false, "a/b": false, "A": false, "-a": false, ".a": false, "a.b": false,
	} {
		if namespacePattern.MatchString(name) != ok {
			t.Errorf("%q: valid = %v, want %v", name, !ok, ok)
		}
	}
}

func TestIsWrite(t *testing.T) {
	for method, want := range map[string]bool{"GET": false, "HEAD": false, "OPTIONS": false, "PUT": true, "POST": true, "PATCH": true, "DELETE": true} {
		if got := isWrite(&http.Request{Method: method}); got != want {
			t.Errorf("%s: %v", method, got)
		}
	}
}

// clock is time that moves when a test says so.
type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func TestTrackerSavesAfterTheDelay(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	tr := newTracker(c.now, 5*time.Second)

	if !tr.touch("a", false) || tr.touch("a", false) {
		t.Error("a database is new only the first time it's seen")
	}
	if got := tr.due(); got != nil {
		t.Errorf("a read made %v due", got)
	}

	tr.touch("a", true)
	c.advance(4 * time.Second)
	if got := tr.due(); got != nil {
		t.Errorf("due before the delay: %v", got)
	}
	// A later write doesn't push the save back: steady writes still save.
	tr.touch("a", true)
	tr.touch("b", true)
	c.advance(time.Second)
	if got, want := tr.due(), []string{"a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := tr.due(); got != nil {
		t.Errorf("a was saved but is due again: %v", got)
	}
	c.advance(4 * time.Second)
	if got, want := tr.due(), []string{"b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, want := tr.all(), []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("seen %v, want %v", got, want)
	}
}

func TestTrackerSavesWhileAWebSocketIsOpen(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	tr := newTracker(c.now, 5*time.Second)

	closed := tr.open("a")
	// Its frames may be writes: it's due every time, even without a write
	// the tracker saw.
	for i := range 3 {
		c.advance(time.Second)
		if got, want := tr.due(), []string{"a"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("round %d: got %v, want %v", i, got, want)
		}
	}
	closed()
	if got := tr.due(); got != nil {
		t.Errorf("due right after closing: %v", got)
	}
	c.advance(5 * time.Second)
	if got, want := tr.due(), []string{"a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("not saved after closing: got %v, want %v", got, want)
	}
	if got := tr.due(); got != nil {
		t.Errorf("still due after it was saved: %v", got)
	}
}
