package gateway

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// NetworkRuleError is an HTTP integration refused by aws-local's network
// rule: a call from a local run may only reach this machine and private
// networks.
type NetworkRuleError struct{ host, ip string }

func (e *NetworkRuleError) Error() string {
	return fmt.Sprintf("aws-local only lets API Gateway integrations call local and private addresses, and %s is %s, which isn't one.", e.host, e.ip)
}

// AllowedIP reports whether an integration may connect to ip: loopback,
// private (10/8, 172.16/12, 192.168/16, fc00::/7), link-local and unspecified
// addresses.
func AllowedIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

// NewLocalClient makes the HTTP client integrations use. The rule is checked
// on the address each connection is made to, after DNS, so a name can't
// point past it. Redirects aren't followed: the backend's answer is the
// response.
func NewLocalClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip == nil || !AllowedIP(ip) {
				return &NetworkRuleError{host: host, ip: host}
			}
			return nil
		},
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, addr)
			},
			TLSHandshakeTimeout: 10 * time.Second,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var contextRef = regexp.MustCompile(`\$\{?context\.([A-Za-z0-9_.]+)\}?`)

// FormatAccessLog fills an accessLogSettings format: $context.name and
// ${context.name} become the request's values, "-" when there is none.
func FormatAccessLog(format string, lookup func(string) (string, bool)) string {
	return contextRef.ReplaceAllStringFunc(format, func(m string) string {
		name := contextRef.FindStringSubmatch(m)[1]
		if v, ok := lookup(name); ok && v != "" {
			return v
		}
		return "-"
	})
}

// LogGroupOf is the log group a CloudWatch Logs ARN names.
func LogGroupOf(arn string) (string, bool) {
	parts := strings.SplitN(arn, ":", 7)
	if len(parts) < 7 || parts[2] != "logs" || parts[5] != "log-group" {
		return "", false
	}
	return strings.TrimSuffix(parts[6], ":*"), true
}
