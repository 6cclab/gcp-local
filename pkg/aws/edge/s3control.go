package edge

import (
	"net"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// S3 Control's SDK adds the account to the configured endpoint hostname.
// Terraform's local proxy delivers that host to the edge when it cannot
// connect directly. Accept it only as a request to this listener.
func localS3ControlProxy(r *http.Request) bool {
	const path = "/v20180820/"
	if r.URL.Scheme != "http" || !strings.HasPrefix(r.URL.Path, path) || r.Host != r.URL.Host {
		return false
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		return false
	}
	account, base, ok := strings.Cut(host, ".")
	if !ok || !awslocal.ValidAccount(account) || account != r.Header.Get("X-Amz-Account-Id") {
		return false
	}
	if base != "localhost" && !net.ParseIP(base).IsLoopback() {
		return false
	}
	addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	_, listenerPort, err := net.SplitHostPort(addr.String())
	return err == nil && port == listenerPort
}
