package awslocal

// What a client of aws-local needs: whether it runs, the variables that
// point the SDKs and the CLI at it, and resetting its state. The CLI and the
// MCP server (in either binary) use these.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/6cclab/stackyard/pkg/local"
)

// EdgeService is the run state's one service: every AWS service is on the
// edge.
const EdgeService = "edge"

// ReadRunState reads aws-local's run state; nil, without an error, when it
// has none.
func ReadRunState() (*local.RunState, error) { return local.ReadRunState(RunStatePath()) }

var healthClient = &http.Client{Timeout: time.Second}

// Running reports whether rs belongs to a live aws-local: its edge answers
// health checks with the recorded pid. A pid alone isn't enough, since the
// OS may have reused it.
func Running(rs *local.RunState) bool {
	if rs == nil {
		return false
	}
	res, err := healthClient.Get(rs.URL(EdgeService) + HealthPath)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	var h local.Health
	return res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(&h) == nil && h.PID == rs.PID
}

// EnvVars are the variables `stackyard aws env` sets for an edge at url. It
// refuses a url that would send clients anywhere but this machine.
func EnvVars(cfg *Config, url string) ([][2]string, error) {
	if !local.IsLocalURL(url) {
		return nil, fmt.Errorf("aws-local's address %q isn't on this machine. Refusing to set up clients: they could reach AWS. Check \"listen\" in the config file, then stop aws-local and start it again", url)
	}
	return [][2]string{
		{"AWS_ENDPOINT_URL", url},
		{"AWS_ACCESS_KEY_ID", "test"},
		{"AWS_SECRET_ACCESS_KEY", "test"},
		{"AWS_REGION", cfg.DefaultRegion},
		{"AWS_DEFAULT_REGION", cfg.DefaultRegion},
		// The CLI and SDKs would otherwise look for real credentials and
		// regions in IMDS when nothing else is set.
		{"AWS_EC2_METADATA_DISABLED", "true"},
	}, nil
}

// ResetTargets are the directories a reset deletes, and what they hold in
// words: one account's, or every account's with the global state (the keys
// STS and IAM issued) when account is "".
func ResetTargets(stateDir, account string) (dirs []string, what string, err error) {
	if account == "" {
		return []string{AccountsDir(stateDir), GlobalDir(stateDir)}, "every account", nil
	}
	if !ValidAccount(account) {
		return nil, "", fmt.Errorf("%q isn't a 12-digit account ID", account)
	}
	return []string{AccountDir(stateDir, account)}, "account " + account, nil
}

// ErrRunning is why Reset refuses: services hold the state open.
var ErrRunning = errors.New("aws-local is running")

// Reset deletes the state of one account, or of every account when account
// is "". It refuses while aws-local runs. It says what it did, in a
// sentence.
func Reset(stateDir, account string) (string, error) {
	if rs, err := ReadRunState(); err == nil && Running(rs) {
		return "", fmt.Errorf("%w (pid %d). Stop it with `stackyard aws stop`, then reset", ErrRunning, rs.PID)
	}
	dirs, what, err := ResetTargets(stateDir, account)
	if err != nil {
		return "", err
	}
	deleted := false
	for _, d := range dirs {
		if _, err := os.Stat(d); err != nil {
			continue
		}
		if err := os.RemoveAll(d); err != nil {
			return "", err
		}
		deleted = true
	}
	if !deleted {
		return fmt.Sprintf("Nothing to delete: %s has no stored state in %s.", what, filepath.Clean(stateDir)), nil
	}
	return fmt.Sprintf("Deleted the state of %s.", what), nil
}
