package gcplocal

import (
	"database/sql"
	"os"
	"path/filepath"

	"github.com/6cclab/stackyard/pkg/local"
)

// ProjectDBFile is the SQLite database inside each project's state directory.
const ProjectDBFile = local.DBFile

// ProjectsDir returns the directory holding one state directory per project.
func ProjectsDir(stateDir string) string {
	return filepath.Join(stateDir, "projects")
}

// ProjectDir returns a project's state directory.
func ProjectDir(stateDir, project string) string {
	return filepath.Join(ProjectsDir(stateDir), project)
}

// OpenProjectDB opens (creating if needed) a project's SQLite database.
func OpenProjectDB(stateDir, project string) (*sql.DB, error) {
	if err := ValidateProjectID(project); err != nil {
		return nil, err
	}
	return local.OpenDB(ProjectDir(stateDir, project))
}

// ListProjects returns the projects that have a state directory.
func ListProjects(stateDir string) ([]string, error) {
	entries, err := os.ReadDir(ProjectsDir(stateDir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var projects []string
	for _, e := range entries {
		if e.IsDir() && ValidateProjectID(e.Name()) == nil {
			projects = append(projects, e.Name())
		}
	}
	return projects, nil
}
