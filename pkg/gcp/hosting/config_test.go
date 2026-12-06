package hosting

import (
	"net/http"
	"testing"
)

func TestHostingRedirects(t *testing.T) {
	c := Config{Redirects: []Redirect{
		{Pattern: Pattern{Glob: "/old/:page*"}, Location: "/new/:page*"},
		{Pattern: Pattern{Regex: `^/archive/(?P<year>\d{4})$`}, Location: "/articles/:year", StatusCode: 302},
		{Pattern: Pattern{Regex: `/users/(\d+)/profile`}, Location: "/users/:1", StatusCode: 302},
		{Pattern: Pattern{Glob: "/**"}, Location: "/fallback", StatusCode: 307},
	}}
	for _, tc := range []struct {
		path, want string
		code       int
	}{
		{"/old/one/two", "/new/one/two", 301},
		{"/archive/2026", "/articles/2026", 302},
		{"/archive/other", "/fallback", 307},
		{"/users/123/profile", "/users/123", 302},
		{"/old/a?b", "/new/a%3Fb", 301},
	} {
		if got, code := c.RedirectFor(tc.path); got != tc.want || code != tc.code {
			t.Errorf("%s: %s %d", tc.path, got, code)
		}
	}
}

func TestHostingRewritesAndHeaders(t *testing.T) {
	c := Config{
		Rewrites: []Rewrite{
			{Pattern: Pattern{Glob: "/api/**"}, Function: "hello"},
			{Pattern: Pattern{Regex: `/backend(/.*)?`}, Run: &RunTarget{ServiceID: "worker"}},
			{Pattern: Pattern{Glob: "**"}, Path: "/index.html"},
		},
		Headers: []Header{
			{Pattern: Pattern{Glob: "**/*.@(css|js)"}, Headers: map[string]string{"Cache-Control": "max-age=3600"}},
			{Pattern: Pattern{Glob: "!/@(private|internal)/**"}, Headers: map[string]string{"X-Public": "yes"}},
			{Pattern: Pattern{Glob: "/assets/*.js"}, Headers: map[string]string{"cache-control": "no-cache"}},
		},
	}
	for _, tc := range []struct {
		path                    string
		header                  http.Header
		function, service, file string
	}{
		{path: "/api/deep/path", function: "hello", header: http.Header{"X-Public": {"yes"}}},
		{path: "/backend", service: "worker", header: http.Header{"X-Public": {"yes"}}},
		{path: "/index.css", file: "/index.html", header: http.Header{"Cache-Control": {"max-age=3600"}, "X-Public": {"yes"}}},
		{path: "/assets/main.js", file: "/index.html", header: http.Header{"Cache-Control": {"no-cache"}, "X-Public": {"yes"}}},
		{path: "/private/hidden", file: "/index.html", header: http.Header{}},
	} {
		got, ok := c.RewriteFor(tc.path)
		service := ""
		if got.Run != nil {
			service = got.Run.ServiceID
		}
		if !ok || got.Function != tc.function || service != tc.service || got.Path != tc.file {
			t.Errorf("%s: %+v", tc.path, got)
		}
		headers := c.HeadersFor(tc.path)
		if len(headers) != len(tc.header) {
			t.Errorf("%s: %v", tc.path, headers)
		}
		for key := range tc.header {
			if headers.Get(key) != tc.header.Get(key) {
				t.Errorf("%s: %v", tc.path, headers)
			}
		}
	}
}

func TestHostingStaticCanonicalURLs(t *testing.T) {
	files := map[string]string{"/index.html": "a", "/page.html": "b", "/about/index.html": "c", "/cat.jpg": "d"}
	for _, tc := range []struct{ path, slash, wantFile, wantLocation string }{
		{"/", "", "/index.html", ""},
		{"/page.html", "REMOVE", "/page.html", "/page"},
		{"/page", "ADD", "/page.html", "/page/"},
		{"/about", "", "/about/index.html", "/about/"},
		{"/about/", "REMOVE", "/about/index.html", "/about"},
		{"/cat.jpg", "ADD", "/cat.jpg", ""},
		{"/missing", "ADD", "", ""},
	} {
		c := Config{CleanURLs: true, TrailingSlash: tc.slash}
		file, location := c.ResolveFile(tc.path, files)
		if file != tc.wantFile || location != tc.wantLocation {
			t.Errorf("%s %s: %s %s", tc.path, tc.slash, file, location)
		}
	}
}
