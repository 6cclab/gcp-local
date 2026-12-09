// Package snapshot saves and restores one project's state directory
// (projects/<p>/ under the state directory: its SQLite database, Cloud
// Storage objects and the emulators' data) so a test suite can return to a
// known state. Snapshots live in <home>/snapshots/<name>/: snapshot.json and
// a data/ copy of the project directory.
//
// The functions copy files and know nothing of running services. Copying the
// directory of a running stack would catch SQLite and the emulators halfway
// through a write, so `stackyard gcp snapshot` has a running stack stop its
// services first (they flush on stop), then calls these.
package snapshot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const (
	manifestFile = "snapshot.json"
	dataDir      = "data"
)

// Info describes a snapshot.
type Info struct {
	Name    string    `json:"name"`
	Project string    `json:"project"`
	Created time.Time `json:"created"`
	Files   int       `json:"files"`
	Bytes   int64     `json:"bytes"`
}

// Dir is where snapshots are kept.
func Dir(home string) string { return filepath.Join(home, "snapshots") }

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ValidateName accepts the names that are safe as a directory name:
// lowercase letters, digits, dots, hyphens and underscores, up to 63
// characters, starting with a letter or digit.
func ValidateName(name string) error {
	if !namePattern.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("%q isn't a valid snapshot name. Use 1 to 63 lowercase letters, digits, dots, hyphens or underscores, starting with a letter or digit", name)
	}
	return nil
}

// NotFoundError is returned when a snapshot doesn't exist.
type NotFoundError struct{ Name string }

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("Snapshot %s not found. List them with `stackyard gcp snapshot list`.", e.Name)
}

// Save copies a project's state directory into snapshot name, replacing a
// snapshot of that name.
func Save(home, stateDir, project, name string, now time.Time) (Info, error) {
	if err := ValidateName(name); err != nil {
		return Info{}, err
	}
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return Info{}, err
	}
	src := gcplocal.ProjectDir(stateDir, project)
	if _, err := os.Stat(src); errors.Is(err, fs.ErrNotExist) {
		return Info{}, fmt.Errorf("Project %s has no stored state. Create a resource in it first.", project)
	}
	root := Dir(home)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return Info{}, err
	}
	tmp, err := os.MkdirTemp(root, ".saving-")
	if err != nil {
		return Info{}, err
	}
	defer os.RemoveAll(tmp)
	files, bytes, err := copyTree(src, filepath.Join(tmp, dataDir))
	if err != nil {
		return Info{}, err
	}
	info := Info{Name: name, Project: project, Created: now.UTC().Truncate(time.Second), Files: files, Bytes: bytes}
	data, _ := json.MarshalIndent(info, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, manifestFile), data, 0o644); err != nil {
		return Info{}, err
	}
	if err := swap(tmp, filepath.Join(root, name)); err != nil {
		return Info{}, err
	}
	return info, nil
}

// Restore replaces a project's state directory with the snapshot's copy. The
// snapshot belongs to one project: its data names that project everywhere,
// so it can't be restored into another. project may be "" for the
// snapshot's own. A failed restore leaves the project as it was.
func Restore(home, stateDir, name, project string) (Info, error) {
	info, err := Read(home, name)
	if err != nil {
		return Info{}, err
	}
	if project != "" && project != info.Project {
		return Info{}, fmt.Errorf("Snapshot %s is of project %s, not %s. Restore it into %s, or save a snapshot of %s.", name, info.Project, project, info.Project, project)
	}
	projects := gcplocal.ProjectsDir(stateDir)
	if err := os.MkdirAll(projects, 0o755); err != nil {
		return Info{}, err
	}
	// Dot-prefixed, so it isn't a project (ListProjects needs a valid ID).
	tmp, err := os.MkdirTemp(projects, ".restoring-")
	if err != nil {
		return Info{}, err
	}
	defer os.RemoveAll(tmp)
	staged := filepath.Join(tmp, info.Project)
	if _, _, err := copyTree(filepath.Join(Dir(home), name, dataDir), staged); err != nil {
		return Info{}, err
	}
	if err := swap(staged, gcplocal.ProjectDir(stateDir, info.Project)); err != nil {
		return Info{}, err
	}
	return info, nil
}

// swap renames src to dst, moving an existing dst aside first and putting it
// back if the rename fails.
func swap(src, dst string) error {
	old := dst + ".replaced"
	os.RemoveAll(old)
	hadOld := true
	if err := os.Rename(dst, old); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		hadOld = false
	}
	if err := os.Rename(src, dst); err != nil {
		if hadOld {
			os.Rename(old, dst)
		}
		return err
	}
	if hadOld {
		os.RemoveAll(old)
	}
	return nil
}

// Read returns a snapshot's description.
func Read(home, name string) (Info, error) {
	if err := ValidateName(name); err != nil {
		return Info{}, err
	}
	data, err := os.ReadFile(filepath.Join(Dir(home), name, manifestFile))
	if errors.Is(err, fs.ErrNotExist) {
		return Info{}, &NotFoundError{name}
	}
	if err != nil {
		return Info{}, err
	}
	var info Info
	if err := json.Unmarshal(data, &info); err != nil {
		return Info{}, fmt.Errorf("read snapshot %s: %w", name, err)
	}
	return info, nil
}

// List returns every snapshot, by name.
func List(home string) ([]Info, error) {
	entries, err := os.ReadDir(Dir(home))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, e := range entries {
		if !e.IsDir() || ValidateName(e.Name()) != nil {
			continue
		}
		if info, err := Read(home, e.Name()); err == nil {
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Delete removes a snapshot.
func Delete(home, name string) error {
	if _, err := Read(home, name); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(Dir(home), name))
}

// copyTree copies the directory src to dst, with its files' modes and its
// symbolic links. Other kinds of file (sockets, say) hold no state and are
// skipped. It returns how many files and bytes it copied.
func copyTree(src, dst string) (files int, bytes int64, err error) {
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case d.Type().IsRegular():
			n, err := copyFile(path, target)
			files++
			bytes += n
			return err
		}
		return nil
	})
	if err != nil {
		err = fmt.Errorf("copy %s: %w", src, err)
	}
	return files, bytes, err
}

func copyFile(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return 0, err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return n, err
}
