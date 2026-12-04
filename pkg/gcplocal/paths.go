package gcplocal

import (
	"bytes"
	"net/http"
	"regexp"
	"strings"
)

// The Google provider before 8.0 sends some paths with the API version
// twice. Its older clients (google.golang.org/api) add their own version to
// the endpoint, and drop the endpoint's version first only for https://
// endpoints (RemoveBasePathVersion matches `http[s]://`, fixed in 8.0 to
// `https?://`). gcp-local's endpoints are http://, so with provider 6.x or
// 7.x a service account is created at /v1/v1/projects/P/serviceAccounts.
// Generated resources send the same endpoint without a second version, so
// one endpoint has to serve both: these wrappers drop the repeat.
var (
	// The prefix a service's paths start with: "/v1", "/sql/v1beta4".
	leadingVersion = regexp.MustCompile(`^(?:/[a-z]+)?/v\d+[a-z0-9]*`)
	// The gateway's: an API's name and its version, "/resource_manager" "/v1".
	apiVersion = regexp.MustCompile(`^/[a-z0-9_]+(/v\d+[a-z0-9]*)`)
)

// OneVersion serves a service port's paths that repeat their leading
// version ("/v1/v1/projects/…", "/sql/v1beta4/sql/v1beta4/…") as the single
// one. Cloud Storage isn't wrapped: its XML paths are /BUCKET/OBJECT.
func OneVersion(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if prefix := leadingVersion.FindString(r.URL.Path); prefix != "" && strings.HasPrefix(r.URL.Path[len(prefix):], prefix+"/") {
			r = without(r, 0, len(prefix))
		}
		h.ServeHTTP(w, r)
	})
}

// OneVersionAfterAPI serves the gateway's paths that repeat the version
// after the API's name ("/resource_manager/v1/v1/projects/…") as the single
// one.
func OneVersionAfterAPI(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := apiVersion.FindStringSubmatchIndex(r.URL.Path); m != nil {
			version := r.URL.Path[m[2]:m[3]]
			if strings.HasPrefix(r.URL.Path[m[1]:], version+"/") {
				r = without(r, m[1], m[1]+len(version))
			}
		}
		h.ServeHTTP(w, r)
	})
}

// without is r with path[start:end] taken out. That part is an API name or
// version, never escaped, so it sits at the same place in RawPath.
func without(r *http.Request, start, end int) *http.Request {
	r2 := r.Clone(r.Context())
	r2.URL.Path = r.URL.Path[:start] + r.URL.Path[end:]
	if raw := r.URL.RawPath; raw != "" {
		r2.URL.RawPath = raw[:start] + raw[end:]
	}
	r2.RequestURI = r2.URL.RequestURI()
	return r2
}

// NotEmulatedFinal answers "not emulated" (501) with 400 to the Google
// provider's DCL-based resources (google_firebaserules_ruleset,
// google_apikeys_key, …): DCL retries any status but 400, 403, 404 and 409
// until the resource's timeout, so a 501 left `apply` "Still creating…" for
// 20 minutes. They're known by their User-Agent ("DeclarativeClientLib/").
// The error body's code changes too, since Google's client libraries read
// the code from it; the message is the same. Everyone else still gets 501.
func NotEmulatedFinal(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.UserAgent(), "DeclarativeClientLib/") {
			w = &finalStatus{ResponseWriter: w}
		}
		h.ServeHTTP(w, r)
	})
}

type finalStatus struct {
	http.ResponseWriter
	rewrite bool // the response is a 501
}

func (f *finalStatus) WriteHeader(code int) {
	if code == http.StatusNotImplemented {
		code, f.rewrite = http.StatusBadRequest, true
	}
	f.ResponseWriter.WriteHeader(code)
}

// Write changes the error body's code (same length, so Content-Length
// holds). Error bodies are written whole, in one call.
func (f *finalStatus) Write(b []byte) (int, error) {
	if f.rewrite {
		b = bytes.ReplaceAll(b, []byte(`"code":501`), []byte(`"code":400`))
		b = bytes.ReplaceAll(b, []byte(`"code": 501`), []byte(`"code": 400`))
	}
	return f.ResponseWriter.Write(b)
}
