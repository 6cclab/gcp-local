package local

import (
	"net"
	"net/url"
	"strings"
)

// IsLocalURL reports whether u is an http URL on this machine: localhost or
// a loopback address (0.0.0.0 and :: reach this machine too).
func IsLocalURL(u string) bool {
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme != "http" {
		return false
	}
	return IsLocalHost(parsed.Hostname())
}

// IsLocalHost reports whether a host name or address is this machine:
// localhost, a .localhost name, or a loopback address.
func IsLocalHost(host string) bool {
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}
