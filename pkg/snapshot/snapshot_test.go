package snapshot

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"local-stack/pkg/localstack"
)

var now = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSaveThenRestoreReturnsTheProjectToTheSavedState(t *testing.T) {
	home, state := t.TempDir(), t.TempDir()
	proj := localstack.ProjectDir(state, "my-project")
	write(t, filepath.Join(proj, "state.db"), "v1")
	write(t, filepath.Join(proj, "storage", "bucket", "1"), "blob")
	if err := os.Symlink("state.db", filepath.Join(proj, "link")); err != nil {
		t.Fatal(err)
	}

	info, err := Save(home, state, "my-project", "base", now)
	if err != nil {
		t.Fatal(err)
	}
	if info.Files != 2 || info.Bytes != int64(len("v1")+len("blob")) || info.Project != "my-project" {
		t.Errorf("info: %+v", info)
	}

	// The project moves on: a file changes, one is added, one is gone.
	write(t, filepath.Join(proj, "state.db"), "v2")
	write(t, filepath.Join(proj, "extra"), "new")
	os.Remove(filepath.Join(proj, "storage", "bucket", "1"))

	if _, err := Restore(home, state, "base", ""); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(proj, "state.db")); got != "v1" {
		t.Errorf("state.db = %q, want v1", got)
	}
	if got := read(t, filepath.Join(proj, "storage", "bucket", "1")); got != "blob" {
		t.Errorf("blob = %q", got)
	}
	if _, err := os.Stat(filepath.Join(proj, "extra")); !os.IsNotExist(err) {
		t.Errorf("a file added after the save survived the restore: %v", err)
	}
	if link, err := os.Readlink(filepath.Join(proj, "link")); err != nil || link != "state.db" {
		t.Errorf("symlink: %q %v", link, err)
	}
	// Nothing is left beside the project.
	entries, _ := os.ReadDir(localstack.ProjectsDir(state))
	if len(entries) != 1 {
		t.Errorf("projects dir has %d entries after restore", len(entries))
	}
}

func TestRestoreLeavesOtherProjectsAlone(t *testing.T) {
	home, state := t.TempDir(), t.TempDir()
	write(t, filepath.Join(localstack.ProjectDir(state, "project-a"), "state.db"), "a1")
	write(t, filepath.Join(localstack.ProjectDir(state, "project-b"), "state.db"), "b1")
	if _, err := Save(home, state, "project-a", "snap", now); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(localstack.ProjectDir(state, "project-a"), "state.db"), "a2")
	write(t, filepath.Join(localstack.ProjectDir(state, "project-b"), "state.db"), "b2")
	if _, err := Restore(home, state, "snap", "project-a"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(localstack.ProjectDir(state, "project-b"), "state.db")); got != "b2" {
		t.Errorf("project-b = %q: the restore touched it", got)
	}
}

func TestRestoreRefusesAnotherProject(t *testing.T) {
	home, state := t.TempDir(), t.TempDir()
	write(t, filepath.Join(localstack.ProjectDir(state, "project-a"), "state.db"), "a")
	if _, err := Save(home, state, "project-a", "snap", now); err != nil {
		t.Fatal(err)
	}
	_, err := Restore(home, state, "snap", "project-b")
	if err == nil || !strings.Contains(err.Error(), "is of project project-a, not project-b") {
		t.Errorf("err = %v", err)
	}
	if _, statErr := os.Stat(localstack.ProjectDir(state, "project-b")); !os.IsNotExist(statErr) {
		t.Errorf("project-b was created: %v", statErr)
	}
}

func TestRestoreIntoAProjectThatWasReset(t *testing.T) {
	home, state := t.TempDir(), t.TempDir()
	write(t, filepath.Join(localstack.ProjectDir(state, "my-project"), "state.db"), "v1")
	if _, err := Save(home, state, "my-project", "base", now); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(localstack.ProjectDir(state, "my-project"))
	if _, err := Restore(home, state, "base", ""); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(localstack.ProjectDir(state, "my-project"), "state.db")); got != "v1" {
		t.Errorf("state.db = %q", got)
	}
}

func TestSaveReplacesASnapshotOfTheSameName(t *testing.T) {
	home, state := t.TempDir(), t.TempDir()
	db := filepath.Join(localstack.ProjectDir(state, "my-project"), "state.db")
	write(t, db, "v1")
	Save(home, state, "my-project", "base", now)
	write(t, db, "v2")
	if _, err := Save(home, state, "my-project", "base", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(home, state, "base", ""); err != nil {
		t.Fatal(err)
	}
	if got := read(t, db); got != "v2" {
		t.Errorf("state.db = %q, want the later save", got)
	}
	if list, _ := List(home); len(list) != 1 {
		t.Errorf("list: %+v", list)
	}
}

func TestSaveWithoutStateSaysSo(t *testing.T) {
	_, err := Save(t.TempDir(), t.TempDir(), "my-project", "base", now)
	if err == nil || !strings.Contains(err.Error(), "Project my-project has no stored state") {
		t.Errorf("err = %v", err)
	}
}

func TestListAndDelete(t *testing.T) {
	home, state := t.TempDir(), t.TempDir()
	write(t, filepath.Join(localstack.ProjectDir(state, "my-project"), "state.db"), "v1")
	Save(home, state, "my-project", "b-second", now)
	Save(home, state, "my-project", "a-first", now)
	// Leftovers of an interrupted save aren't snapshots.
	os.MkdirAll(filepath.Join(Dir(home), ".saving-123"), 0o755)

	list, err := List(home)
	if err != nil || len(list) != 2 || list[0].Name != "a-first" || list[1].Name != "b-second" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if err := Delete(home, "a-first"); err != nil {
		t.Fatal(err)
	}
	var nf *NotFoundError
	if err := Delete(home, "a-first"); !errors.As(err, &nf) {
		t.Errorf("second delete: %v", err)
	}
	if _, err := Restore(home, state, "a-first", ""); !errors.As(err, &nf) {
		t.Errorf("restore of a deleted snapshot: %v", err)
	}
	if list, _ := List(t.TempDir()); len(list) != 0 {
		t.Errorf("list of an empty home: %+v", list)
	}
}

func TestValidateName(t *testing.T) {
	for _, ok := range []string{"base", "after-login", "v1.2", "a_b", "0start"} {
		if err := ValidateName(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".hidden", "../x", "a/b", "Upper", "-x", "a..b", strings.Repeat("a", 64), "with space"} {
		if err := ValidateName(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
