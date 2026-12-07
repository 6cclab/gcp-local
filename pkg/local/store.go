package local

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite" // pure Go: builds without a C compiler (CGO_ENABLED=0)
)

// SQLiteDriver is the database/sql driver name of the SQLite driver this
// package registers.
const SQLiteDriver = "sqlite"

// DBFile is the SQLite database inside each state directory (a gcp-local
// project's, an aws-local account's).
const DBFile = "state.db"

// OpenDB opens (creating if needed) the SQLite database DBFile in dir,
// in WAL mode with a busy timeout and foreign keys on.
func OpenDB(dir string) (*sql.DB, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     filepath.Join(dir, DBFile),
		RawQuery: "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate",
	}).String()
	db, err := sql.Open(SQLiteDriver, dsn)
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
		return nil, fmt.Errorf("open %s: %w", filepath.Join(dir, DBFile), err)
	}
	return db, nil
}

// openMu serializes OpenDB's switch to WAL.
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

// StateKey is a short hash of a state directory. Container and image names
// carry it, so two homes (two test runs, say) don't share them.
func StateKey(stateDir string) string {
	sum := sha256.Sum256([]byte(stateDir))
	return hex.EncodeToString(sum[:4])
}
