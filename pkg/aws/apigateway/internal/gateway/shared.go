package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"github.com/6cclab/stackyard/pkg/local"
	"net"
	"net/http"
	"regexp"
	"strings"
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

type dialKey struct{}

type dialTarget struct{ address, serverName string }

// WithDial makes the connections a request on a NewLocalClient opens go to
// address (host:port) instead of the one its URL names, as API Gateway does
// for a request through a VPC link: the URL's host stays the Host header and
// the TLS name. serverName, when set, is the TLS name instead.
func WithDial(ctx context.Context, address, serverName string) context.Context {
	return context.WithValue(ctx, dialKey{}, dialTarget{address, serverName})
}

type tlsKey struct{}

type tlsOptions struct {
	roots    *x509.CertPool
	insecure bool
}

// WithTLS sets how a request on a NewLocalClient checks the server's
// certificate: against roots (the system's when nil), or not at all.
func WithTLS(ctx context.Context, roots *x509.CertPool, insecure bool) context.Context {
	return context.WithValue(ctx, tlsKey{}, tlsOptions{roots, insecure})
}

// NewLocalClient makes the HTTP client integrations use. The rule is checked
// on the address each connection is made to, after DNS, so a name can't
// point past it. Redirects aren't followed: the backend's answer is the
// response.
func NewLocalClient() *http.Client {
	dialer := local.PrivateDialer(10*time.Second, AllowedIP, func(host string) error {
		return &NetworkRuleError{host: host, ip: host}
	})
	dial := func(ctx context.Context, network, addr string) (net.Conn, string, error) {
		name, _, _ := net.SplitHostPort(addr)
		if t, ok := ctx.Value(dialKey{}).(dialTarget); ok {
			addr = t.address
			if t.serverName != "" {
				name = t.serverName
			}
		}
		conn, err := dialer.DialContext(ctx, network, addr)
		return conn, name, err
	}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, _, err := dial(ctx, network, addr)
				return conn, err
			},
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, name, err := dial(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				config := &tls.Config{ServerName: name}
				if o, ok := ctx.Value(tlsKey{}).(tlsOptions); ok {
					config.RootCAs, config.InsecureSkipVerify = o.roots, o.insecure
				}
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				secure := tls.Client(conn, config)
				if err := secure.HandshakeContext(ctx); err != nil {
					conn.Close()
					return nil, err
				}
				return secure, nil
			},
			DisableKeepAlives: true,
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
