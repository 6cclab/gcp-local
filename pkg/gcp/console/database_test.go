package console

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The console reads and edits the Realtime Database as its owner, so the
// database's security rules don't stop it; other services get no such header.
func TestProxyReachesTheDatabaseAsOwner(t *testing.T) {
	var got map[string]string = map[string]string{}
	handler := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got[name] = r.Header.Get("Authorization") + " " + r.URL.RequestURI()
		})
	}
	database, other := httptest.NewServer(handler("database")), httptest.NewServer(handler("other"))
	defer database.Close()
	defer other.Close()
	c := &Console{URLs: map[string]string{"database": database.URL, "other": other.URL}}
	for _, service := range []string{"database", "other"} {
		c.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/_gcp-local/api/v1/proxy/"+service+"/.json?ns=my-project&shallow=true", nil))
	}
	if want := "Bearer owner /.json?ns=my-project&shallow=true"; got["database"] != want {
		t.Errorf("the database got %q, want %q", got["database"], want)
	}
	if want := " /.json?ns=my-project&shallow=true"; got["other"] != want {
		t.Errorf("another service got %q, want %q", got["other"], want)
	}
}
