package gcplocal

import (
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/local"
)

func TestCheckLocalRefusesAServiceThatIsMissingOrElsewhere(t *testing.T) {
	good := local.RunningService{Name: "storage", URL: "http://localhost:9001"}
	if err := CheckLocal(&local.RunState{Services: []local.RunningService{good}}); err != nil {
		t.Errorf("local run state refused: %v", err)
	}
	// No services: nothing to point anywhere.
	if err := CheckLocal(&local.RunState{}); err != nil {
		t.Errorf("empty run state refused: %v", err)
	}
	for _, tc := range []struct {
		name string
		svc  local.RunningService
		want string
	}{
		{"missing URL", local.RunningService{Name: "pubsub"}, "has no URL for pubsub"},
		{"Google", local.RunningService{Name: "pubsub", URL: "https://pubsub.googleapis.com"}, "puts pubsub at https://pubsub.googleapis.com"},
		{"another machine", local.RunningService{Name: "pubsub", URL: "http://10.0.0.5:9002"}, "isn't on this machine"},
	} {
		err := CheckLocal(&local.RunState{Services: []local.RunningService{good, tc.svc}})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to say %q", tc.name, err, tc.want)
		}
	}
}

func TestEmulatorConflicts(t *testing.T) {
	rs := &local.RunState{Services: []local.RunningService{
		{Name: "storage", URL: "http://localhost:9001"},
		{Name: "pubsub", URL: "http://localhost:9002"},
	}}
	env := map[string]string{
		"STORAGE_EMULATOR_HOST":   "http://localhost:9001/", // gcp-local's own, with a slash
		"PUBSUB_EMULATOR_HOST":    "localhost:8085",         // another emulator, or a stale port
		"FIRESTORE_EMULATOR_HOST": "localhost:8080",         // gcp-local doesn't serve Firestore here
		"SPANNER_EMULATOR_HOST":   "  ",                     // blank is unset
	}
	got := EmulatorConflicts(rs, func(k string) string { return env[k] })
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
