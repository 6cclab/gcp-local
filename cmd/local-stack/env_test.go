package main

import (
	"strings"
	"testing"

	"local-stack/pkg/localstack"
)

func TestEnvRefusesARunStateThatLeavesThisMachine(t *testing.T) {
	cfg := &localstack.Config{DefaultProject: "my-project"}
	rs := &localstack.RunState{Services: []localstack.RunningService{
		{Name: "storage", URL: "http://localhost:9001"},
		{Name: "pubsub", URL: "https://pubsub.googleapis.com"},
	}}
	vars, err := envVars(cfg, rs)
	if err == nil || vars != nil || !strings.Contains(err.Error(), "pubsub at https://pubsub.googleapis.com") {
		t.Errorf("vars = %v, err = %v", vars, err)
	}
	rs.Services[1].URL = "http://localhost:9002"
	if vars, err = envVars(cfg, rs); err != nil || len(vars) < 3 {
		t.Errorf("local run state: vars = %v, err = %v", vars, err)
	}
}

func TestEnvWarnsAboutAStaleEmulatorVariable(t *testing.T) {
	rs := &localstack.RunState{Services: []localstack.RunningService{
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
		!strings.Contains(got[0], "FIRESTORE_EMULATOR_HOST is set to localhost:8080, but local-stack isn't serving firestore") ||
		!strings.Contains(got[1], "PUBSUB_EMULATOR_HOST is set to localhost:8085, not local-stack's localhost:9002") {
		t.Errorf("warnings:\n%s", strings.Join(got, "\n"))
	}
	if got := envWarnings(rs, func(string) string { return "" }); len(got) != 0 {
		t.Errorf("clean environment warned: %v", got)
	}
}
