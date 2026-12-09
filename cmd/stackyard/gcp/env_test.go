package gcp

import (
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/local"
)

func TestEnvWarnsAboutAStaleEmulatorVariable(t *testing.T) {
	rs := &local.RunState{Services: []local.RunningService{
		{Name: "storage", URL: "http://localhost:9001"},
		{Name: "pubsub", URL: "http://localhost:9002"},
	}}
	env := map[string]string{
		"STORAGE_EMULATOR_HOST":   "http://localhost:9001", // ours: no warning
		"PUBSUB_EMULATOR_HOST":    "localhost:8085",
		"FIRESTORE_EMULATOR_HOST": "localhost:8080",
	}
	got := envWarnings(rs, func(k string) string { return env[k] })
	if len(got) != 2 ||
		!strings.Contains(got[0], "FIRESTORE_EMULATOR_HOST is set to localhost:8080, but gcp-local isn't serving firestore") ||
		!strings.Contains(got[1], "PUBSUB_EMULATOR_HOST is set to localhost:8085, not gcp-local's localhost:9002") {
		t.Errorf("warnings:\n%s", strings.Join(got, "\n"))
	}
	if got := envWarnings(rs, func(string) string { return "" }); len(got) != 0 {
		t.Errorf("clean environment warned: %v", got)
	}
}
