// Package dns emulates the Cloud DNS API (v1, and v1beta2 on the same paths)
// and answers DNS queries over UDP and TCP.
package dns

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
)

const serviceName = "dns"

// migrations is the Cloud DNS schema. Append new steps; never edit old ones.
var migrations = []string{`
-- Zones, policies, response policies, rules and operations are stored as the
-- JSON the API returns. kind is "zone", "policy", "responsePolicy", "rule" or
-- "operation"; parent is the zone, or the response policy of a rule.
CREATE TABLE docs (
	kind   TEXT NOT NULL,
	parent TEXT NOT NULL,
	name   TEXT NOT NULL,
	doc    TEXT NOT NULL,
	PRIMARY KEY (kind, parent, name)
);
CREATE TABLE rrsets (
	zone TEXT NOT NULL,
	name TEXT NOT NULL,
	type TEXT NOT NULL,
	doc  TEXT NOT NULL,
	PRIMARY KEY (zone, name, type)
);
CREATE TABLE changes (
	zone TEXT NOT NULL,
	id   INTEGER NOT NULL,
	doc  TEXT NOT NULL,
	PRIMARY KEY (zone, id)
);
`}

// Service is the Cloud DNS emulator's state: one SQLite database per project.
// One mutex guards all of it, queries included.
type Service struct {
	stateDir string
	options  Options
	now      func() time.Time

	mu     sync.Mutex
	dbs    map[string]*sql.DB // project → database
	lastID int64
}

// Open loads every project's Cloud DNS state under stateDir. now is the clock
// for ids and timestamps; nil means time.Now.
func Open(stateDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	s := &Service{stateDir: stateDir, now: now, dbs: map[string]*sql.DB{}}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range projects {
		if _, err := s.db(p); err != nil {
			s.closeLocked()
			return nil, err
		}
	}
	return s, nil
}

// Close closes every project database.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeLocked()
}

func (s *Service) closeLocked() error {
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// db returns a project's database, opening and migrating it on first use.
// Callers hold s.mu.
func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, serviceName, migrations); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

// nextID returns an id for a zone, policy or operation: the time in
// microseconds, bumped so ids only ever increase. Callers hold s.mu.
func (s *Service) nextID() int64 {
	id := s.now().UnixMicro()
	if id <= s.lastID {
		id = s.lastID + 1
	}
	s.lastID = id
	return id
}

// timestamp formats a time as the API does: RFC 3339 with milliseconds.
func timestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// ---- Documents ----

// doc is a resource as JSON. Fields gcp-local doesn't model are kept as sent.
type doc = map[string]any

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func decodeDoc(raw string) (doc, error) {
	d := doc{}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&d); err != nil {
		return nil, err
	}
	return d, nil
}

func str(d doc, key string) string {
	s, _ := d[key].(string)
	return s
}

func putDoc(db execer, kind, parent, name string, d doc) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO docs (kind, parent, name, doc) VALUES (?, ?, ?, ?)
		ON CONFLICT (kind, parent, name) DO UPDATE SET doc = excluded.doc`, kind, parent, name, string(b))
	return err
}

// getDoc returns nil when there is no such document.
func getDoc(db *sql.DB, kind, parent, name string) (doc, error) {
	var raw string
	err := db.QueryRow(`SELECT doc FROM docs WHERE kind = ? AND parent = ? AND name = ?`, kind, parent, name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeDoc(raw)
}

func listDocs(db *sql.DB, kind, parent string) ([]doc, error) {
	rows, err := db.Query(`SELECT doc FROM docs WHERE kind = ? AND parent = ? ORDER BY name`, kind, parent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []doc
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		d, err := decodeDoc(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func deleteDoc(db execer, kind, parent, name string) error {
	_, err := db.Exec(`DELETE FROM docs WHERE kind = ? AND parent = ? AND name = ?`, kind, parent, name)
	return err
}

// ---- Console ----

// ZoneSummary describes a managed zone for the console.
type ZoneSummary struct {
	Name, DNSName, Visibility string
	RecordSets                int
}

// Summaries lists a project's managed zones.
func (s *Service) Summaries(project string) ([]ZoneSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	zones, err := listDocs(db, "zone", "")
	if err != nil {
		return nil, err
	}
	var out []ZoneSummary
	for _, z := range zones {
		sum := ZoneSummary{Name: str(z, "name"), DNSName: str(z, "dnsName"), Visibility: str(z, "visibility")}
		if err := db.QueryRow(`SELECT COUNT(*) FROM rrsets WHERE zone = ?`, sum.Name).Scan(&sum.RecordSets); err != nil {
			return nil, fmt.Errorf("count %s: %w", sum.Name, err)
		}
		out = append(out, sum)
	}
	return out, nil
}
