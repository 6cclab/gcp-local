package gcp

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// fakeLeftoverDocker puts a docker command on PATH that lists two containers
// for any label filter and records what it removes.
func fakeLeftoverDocker(t *testing.T) (removed string) {
	t.Helper()
	dir := t.TempDir()
	removed = filepath.Join(dir, "removed")
	script := `#!/bin/sh
case "$1" in
info) echo 29.0.0 ;;
ps) case "$*" in
    *"{{.ID}}"*) printf 'id1\nid2\n' ;;
    *) printf 'gcp-local-run-k-hello-0\ngcp-local-sql-k-db\n' ;;
    esac ;;
rm) shift; echo "$@" >> "` + removed + `" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(gcplocal.EnvHome, t.TempDir())
	return removed
}

// With nothing running, stop removes the containers a killed gcp-local left
// behind, and status names them.
func TestStopRemovesWhatAKilledStackLeft(t *testing.T) {
	removed := fakeLeftoverDocker(t)
	configPath := gcplocal.DefaultConfigPath()

	var status bytes.Buffer
	st := newStatusCmd(&configPath)
	st.SetOut(&status)
	st.SetArgs(nil)
	st.SetContext(context.Background())
	_ = st.Execute() // exits 3: not running
	if want := "A killed gcp-local left 2 containers running (gcp-local-run-k-hello-0, gcp-local-sql-k-db)"; !strings.Contains(status.String(), want) {
		t.Errorf("status:\n%s\nwant it to say %q", status.String(), want)
	}

	var stop bytes.Buffer
	sc := newStopCmd(&configPath)
	sc.SetOut(&stop)
	sc.SetArgs(nil)
	sc.SetContext(context.Background())
	if err := sc.Execute(); err != nil {
		t.Fatal(err)
	}
	if want := "Removed 2 containers a killed gcp-local left running."; !strings.Contains(stop.String(), want) {
		t.Errorf("stop:\n%s\nwant it to say %q", stop.String(), want)
	}
	got, _ := os.ReadFile(removed)
	if strings.TrimSpace(string(got)) != "-f id1 id2" {
		t.Errorf("docker rm got %q, want -f id1 id2", got)
	}
}
