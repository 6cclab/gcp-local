// Package resttest provides an in-memory HTTP client for REST service tests.
package resttest

import (
	"net/http"
	"net/http/httptest"
)

type transport struct{ handler http.Handler }

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	w := httptest.NewRecorder()
	t.handler.ServeHTTP(w, r)
	return w.Result(), nil
}

// Client serves requests in memory so REST client tests need no listener.
func Client(handler http.Handler) *http.Client {
	return &http.Client{Transport: transport{handler}}
}
