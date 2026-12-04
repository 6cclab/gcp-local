package gcplocal

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	_ "github.com/mattn/go-sqlite3"
)

// ProjectDBFile is the SQLite database inside each project's state directory.
const ProjectDBFile = "state.db"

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
	return OpenDB(ProjectDir(stateDir, project))
}

// OpenDB opens (creating if needed) the SQLite database ProjectDBFile in dir,
// in WAL mode with a busy timeout and foreign keys on.
func OpenDB(dir string) (*sql.DB, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     filepath.Join(dir, ProjectDBFile),
		RawQuery: "_busy_timeout=5000&_foreign_keys=on&_txlock=immediate",
	}).String()
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	// Switching a new database to WAL needs an exclusive lock, and SQLite
	// can fail it with "database is locked" without waiting for the busy
	// timeout. Services open a project's database concurrently (a Terraform
	// apply creating a bucket and a topic at once), so the switch happens
	// once, under a lock. WAL is stored in the file, so the pool's later
	// connections don't repeat it (it's not in the DSN).
	openMu.Lock()
	_, err = db.Exec(`PRAGMA journal_mode = WAL`)
	openMu.Unlock()
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", filepath.Join(dir, ProjectDBFile), err)
	}
	return db, nil
}

// openMu serializes OpenProjectDB's switch to WAL.
var openMu sync.Mutex

// Migrate applies a service's pending schema steps. Step i (0-based) is version
// i+1; versions already recorded for the service are skipped, so steps must only
// ever be appended.
func Migrate(db *sql.DB, service string, steps []string) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		service TEXT NOT NULL,
		version INTEGER NOT NULL,
		PRIMARY KEY (service, version)
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	// The version is read inside each step's transaction, which takes the write
	// lock at BEGIN (_txlock=immediate), so two connections migrating the same
	// service at once run each step exactly once.
	for {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		var current int
		if err := tx.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations WHERE service = ?`, service).Scan(&current); err != nil {
			tx.Rollback()
			return fmt.Errorf("read %s schema version: %w", service, err)
		}
		if current >= len(steps) {
			return tx.Rollback()
		}
		if _, err := tx.Exec(steps[current]); err != nil {
			tx.Rollback()
			return fmt.Errorf("%s migration %d: %w", service, current+1, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (service, version) VALUES (?, ?)`, service, current+1); err != nil {
			tx.Rollback()
			return fmt.Errorf("record %s migration %d: %w", service, current+1, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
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

// StateKey is a short hash of a state directory. Container and image names
// carry it, so two gcp-local homes (two test runs, say) don't share them.
func StateKey(stateDir string) string {
	sum := sha256.Sum256([]byte(stateDir))
	return hex.EncodeToString(sum[:4])
}
