package gcplocal

import (
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/local"
)

func TestEnvRefusesARunStateThatLeavesThisMachine(t *testing.T) {
	cfg := &Config{DefaultProject: "my-project"}
	rs := &local.RunState{Services: []local.RunningService{
		{Name: "storage", URL: "http://localhost:9001"},
		{Name: "pubsub", URL: "https://pubsub.googleapis.com"},
	}}
	vars, err := EnvVars(cfg, rs)
	if err == nil || vars != nil || !strings.Contains(err.Error(), "pubsub at https://pubsub.googleapis.com") {
		t.Errorf("vars = %v, err = %v", vars, err)
	}
	rs.Services[1].URL = "http://localhost:9002"
	if vars, err = EnvVars(cfg, rs); err != nil || len(vars) < 3 {
		t.Errorf("local run state: vars = %v, err = %v", vars, err)
	}
}
