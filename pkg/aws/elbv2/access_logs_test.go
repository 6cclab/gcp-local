package elbv2

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strconv"
	"testing"
	"time"
)

func TestAccessLogLine(t *testing.T) {
	start := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	got := accessLogLine(accessEntry{kind: "https", start: start, end: start.Add(time.Second), balancer: "app/test/id",
		client: "[::1]:1234", target: "127.0.0.1:8080", group: "target-group", status: 200, backendStatus: "200",
		received: 10, sent: 80, request: "GET https://example.test:443/path HTTP/1.1", agent: `agent "v1"`, trace: "Root=1",
		domain: "example.test", certificate: "cert", cipher: "TLS_AES_128_GCM_SHA256", tlsVersion: "TLSv1.3", priority: "10", actions: "forward"})
	want := "https 2026-12-04T12:00:01Z app/test/id ::1:1234 127.0.0.1:8080 -1 -1 -1 200 200 10 80 " +
		`"GET https://example.test:443/path HTTP/1.1" "agent \"v1\"" TLS_AES_128_GCM_SHA256 TLSv1.3 target-group "Root=1" "example.test" "cert" 10 ` +
		`2026-12-04T12:00:00Z "forward" "-" "-" "127.0.0.1:8080" "200" "-" "-" - "-" "-" "-" 127.0.0.1 - -` + "\n"
	if got != want {
		t.Fatalf("access log:\n%s\nwant:\n%s", got, want)
	}
}

func TestForwardedHeaderModes(t *testing.T) {
	for _, tc := range []struct {
		mode, forwarded string
		preserve        bool
		host            string
	}{
		{"append", "192.0.2.3, 127.0.0.1", false, "app.example.test:8443"},
		{"preserve", "192.0.2.3", true, "app.example.test:48000"},
		{"remove", "", false, "app.example.test:8443"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			in := httptest.NewRequest(http.MethodGet, "http://app.example.test:48000/resource", nil)
			in.RemoteAddr = "127.0.0.1:12345"
			in.Header.Set("X-Forwarded-For", "192.0.2.3")
			out := in.Clone(t.Context())
			out.Header.Del("X-Forwarded-For")
			lb := &resource{Attributes: map[string]string{"routing.http.xff_header_processing.mode": tc.mode,
				"routing.http.preserve_host_header.enabled": strconv.FormatBool(tc.preserve)}}
			proxyHeaders(&httputil.ProxyRequest{In: in, Out: out}, lb, &resource{Data: fields{"Port": float64(8443)}})
			if v := out.Header.Get("X-Forwarded-For"); v != tc.forwarded || out.Host != tc.host {
				t.Fatalf("forwarded-for %q, host %q", v, out.Host)
			}
		})
	}
}
