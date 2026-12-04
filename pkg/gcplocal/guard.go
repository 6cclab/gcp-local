package gcplocal

import (
	"fmt"
	"net"
	"net/url"
	"sort"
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

// CheckLocal refuses a run state that would send a client to a host that
// isn't this machine, most of all Google's: a service whose URL is empty or
// not local. `gcp-local env` and client.SetEndpoints call it before they
// give out any setting. A service that isn't in the run state (disabled)
// has no URL to check.
func (rs *RunState) CheckLocal() error {
	for _, s := range rs.Services {
		if s.URL == "" {
			return fmt.Errorf("The run state (%s) has no URL for %s. Refusing to set up clients: they could reach Google Cloud. Stop gcp-local and start it again.", RunStatePath(), s.Name)
		}
		if !IsLocalURL(s.URL) {
			return fmt.Errorf("The run state (%s) puts %s at %s, which isn't on this machine. Refusing to set up clients: they could reach Google Cloud. Stop gcp-local and start it again, and check \"listen\" in the config file.", RunStatePath(), s.Name, s.URL)
		}
	}
	return nil
}

// EmulatorConflict is an emulator variable that is set in the environment to
// something other than gcp-local's address.
type EmulatorConflict struct {
	Variable string
	Value    string // what the environment has
	Service  string
	Want     string // gcp-local's value; "" when it doesn't serve the service
}

// EmulatorConflicts lists the emulator variables (STORAGE_EMULATOR_HOST and
// the like) that getenv returns a value for that isn't the one gcp-local
// would set: a stale address from an earlier run, or another emulator's. A
// client that reads such a variable doesn't reach gcp-local.
func (rs *RunState) EmulatorConflicts(getenv func(string) string) []EmulatorConflict {
	var out []EmulatorConflict
	for service, variable := range emulatorHostEnv {
		have := strings.TrimSpace(getenv(variable))
		if have == "" {
			continue
		}
		want := ""
		if u := rs.URL(service); u != "" {
			_, want, _ = EmulatorHost(service, u)
		}
		if want == "" || normalizeHost(have) != normalizeHost(want) {
			out = append(out, EmulatorConflict{Variable: variable, Value: have, Service: service, Want: want})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Variable < out[j].Variable })
	return out
}

// normalizeHost compares "localhost:9001" with "http://localhost:9001/".
func normalizeHost(v string) string {
	v = strings.TrimPrefix(strings.ToLower(v), "http://")
	return strings.TrimSuffix(v, "/")
}
