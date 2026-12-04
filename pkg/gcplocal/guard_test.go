package gcplocal

import (
	"strings"
	"testing"
)

func TestIsLocalURL(t *testing.T) {
	for _, u := range []string{
		"http://localhost:9001", "http://LOCALHOST:9001", "http://127.0.0.1:9001", "http://127.1.2.3:1",
		"http://[::1]:9001", "http://0.0.0.0:9001", "http://dev.localhost:80",
	} {
		if !IsLocalURL(u) {
			t.Errorf("%s isn't local?", u)
		}
	}
	for _, u := range []string{
		"", "localhost:9001", "https://localhost:9001", "https://storage.googleapis.com", "http://storage.googleapis.com",
		"http://10.0.0.5:9001", "http://localhost.evil.com:9001", "http://evil.com/localhost", "http://127.0.0.1.evil.com", "ftp://localhost", "://bad",
	} {
		if IsLocalURL(u) {
			t.Errorf("%s is local?", u)
		}
	}
}

func TestCheckLocalRefusesAServiceThatIsMissingOrElsewhere(t *testing.T) {
	good := RunningService{Name: "storage", URL: "http://localhost:9001"}
	if err := (&RunState{Services: []RunningService{good}}).CheckLocal(); err != nil {
		t.Errorf("local run state refused: %v", err)
	}
	// No services: nothing to point anywhere.
	if err := (&RunState{}).CheckLocal(); err != nil {
		t.Errorf("empty run state refused: %v", err)
	}
	for _, tc := range []struct {
		name string
		svc  RunningService
		want string
	}{
		{"missing URL", RunningService{Name: "pubsub"}, "has no URL for pubsub"},
		{"Google", RunningService{Name: "pubsub", URL: "https://pubsub.googleapis.com"}, "puts pubsub at https://pubsub.googleapis.com"},
		{"another machine", RunningService{Name: "pubsub", URL: "http://10.0.0.5:9002"}, "isn't on this machine"},
	} {
		err := (&RunState{Services: []RunningService{good, tc.svc}}).CheckLocal()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to say %q", tc.name, err, tc.want)
		}
	}
}

func TestEmulatorConflicts(t *testing.T) {
	rs := &RunState{Services: []RunningService{
		{Name: "storage", URL: "http://localhost:9001"},
		{Name: "pubsub", URL: "http://localhost:9002"},
	}}
	env := map[string]string{
		"STORAGE_EMULATOR_HOST":   "http://localhost:9001/", // gcp-local's own, with a slash
		"PUBSUB_EMULATOR_HOST":    "localhost:8085",         // another emulator, or a stale port
		"FIRESTORE_EMULATOR_HOST": "localhost:8080",         // gcp-local doesn't serve Firestore here
		"SPANNER_EMULATOR_HOST":   "  ",                     // blank is unset
	}
	got := rs.EmulatorConflicts(func(k string) string { return env[k] })
	if len(got) != 2 {
		t.Fatalf("conflicts: %+v", got)
	}
	if got[0].Variable != "FIRESTORE_EMULATOR_HOST" || got[0].Want != "" || got[0].Value != "localhost:8080" {
		t.Errorf("firestore: %+v", got[0])
	}
	if got[1].Variable != "PUBSUB_EMULATOR_HOST" || got[1].Want != "localhost:9002" || got[1].Service != "pubsub" {
		t.Errorf("pubsub: %+v", got[1])
	}
}

func TestIsLocalHost(t *testing.T) {
	for _, h := range []string{"localhost", "LocalHost", "shop.localhost", "127.0.0.1", "127.9.9.9", "::1", "[::1]", "0.0.0.0"} {
		if !IsLocalHost(h) {
			t.Errorf("%s isn't local?", h)
		}
	}
	for _, h := range []string{"", "example.com", "localhost.example.com", "10.0.0.5", "192.168.1.1", "hooks.slack.com", "127.0.0.1.example.com"} {
		if IsLocalHost(h) {
			t.Errorf("%s is local?", h)
		}
	}
}
