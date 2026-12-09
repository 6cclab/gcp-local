// Package firestore runs Google's Firestore emulator in Docker behind
// gcp-local's Firestore port, and adds what the emulator lacks: the
// Firestore Admin API (databases, indexes, fields) for IaC, data that
// survives restarts, and triggers for Cloud Run functions.
//
// Documents, queries, transactions and real-time listeners are the
// emulator's own; gcp-local proxies them. The emulator starts with the
// first request for data, so a stack that doesn't use Firestore doesn't pay
// for it. Each database's data is exported
// under the project's state directory every few seconds after a write and
// when gcp-local stops, and imported when the emulator starts.
package firestore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/emulatorexport"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/local"
)

// DefaultImage is the Cloud SDK image with the Firestore emulator, pinned so
// every run uses the same emulator.
const DefaultImage = "gcr.io/google.com/cloudsdktool/google-cloud-cli:594.0.1-emulators"

const (
	emulatorJar  = "/google-cloud-sdk/platform/cloud-firestore-emulator/cloud-firestore-emulator.jar"
	emulatorPort = "8080"
	stateMount   = "/state" // where the state directory is mounted in the container
)

const migrationKey = "firestore"

// migrations is the Firestore schema. Append new steps; never edit old ones.
var migrations = []string{`
CREATE TABLE fs_databases (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE fs_indexes (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE fs_fields (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE fs_triggers (
	id   TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
CREATE TABLE fs_seen (
	database TEXT PRIMARY KEY
);
` + lro.Schema("fs_operations"), `
CREATE TABLE fs_rulesets (name TEXT PRIMARY KEY, body BLOB NOT NULL);
CREATE TABLE fs_releases (name TEXT PRIMARY KEY, body BLOB NOT NULL);
CREATE TABLE fs_rules (path TEXT PRIMARY KEY, body BLOB NOT NULL);
CREATE TABLE fs_schedules (name TEXT PRIMARY KEY, spec TEXT NOT NULL);
CREATE TABLE fs_backups (name TEXT PRIMARY KEY, spec TEXT NOT NULL);
CREATE TABLE fs_backup_runs (name TEXT PRIMARY KEY, snapshot INTEGER NOT NULL);
CREATE TABLE fs_restore_requests (name TEXT PRIMARY KEY, spec TEXT NOT NULL);
`}

// Options wires the service to the rest of gcp-local.
type Options struct {
	// RulesGuard enforces IAM on the Firebase Rules management API.
	RulesGuard *iamcheck.Guard
	// EventClient sends matched events to their destinations.
	EventClient *http.Client
	Runtime     containers.Runtime
	// SkipIndexChecks allows queries to use the emulator's index-free planner.
	SkipIndexChecks bool
	Storage         emulatorexport.Storage
	Tokens          *iamcheck.Tokens
	// Image replaces DefaultImage.
	Image string
	// EventsHost is where the emulator, from its container, posts trigger
	// events: this service's own port (host.docker.internal:9007). Empty
	// means no triggers.
	EventsHost string
	// Wait returns a channel that receives after d; nil means time.After.
	// Tests step retries with it.
	Wait func(d time.Duration) <-chan time.Time
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// TTLInterval is how often documents past their TTL are deleted; zero
	// means a minute. Tests call ExpireDocuments instead.
	TTLInterval time.Duration
	// ExportDelay is how soon after a write the data is saved; zero means 5s.
	ExportDelay time.Duration
}

// Service is the Firestore emulator and its Admin API.
type Service struct {
	adminServer // the Admin API, in admin.go
	*lro.Store  // its operations

	opts     Options
	stateDir string
	stateKey string

	tickMu          sync.Mutex
	rulesMu         sync.Mutex
	authMu          sync.Mutex
	writeIdentities map[string][]*writeIdentity
	mu              sync.Mutex
	dbs             map[string]*sql.DB
	seen            map[string]bool // databases (projects/P/databases/D) that may hold data
	dirty           map[string]bool // databases written since their last export

	datastoreSnapshots SnapshotBackend // guarded by mu

	// The emulator: ready closes once it answers (addr set) or fails to
	// start (startErr set).
	startOnce sync.Once
	requested atomic.Bool // something asked for the emulator
	ready     chan struct{}
	addr      string
	startErr  error
	// triggerAddr is the emulator's address once start has taken the kept
	// triggers to register (guarded by mu): a trigger set after that
	// registers itself.
	triggerAddr string
	client      *http.Client

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// deliveries counts trigger events being delivered or waiting to retry.
	deliveries sync.WaitGroup
}

// Open opens the service. The emulator starts with the first request for
// data, which waits for it.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Image == "" {
		opts.Image = DefaultImage
	}
	if opts.Wait == nil {
		opts.Wait = time.After
	}
	if opts.ExportDelay == 0 {
		opts.ExportDelay = 5 * time.Second
	}
	if opts.TTLInterval == 0 {
		opts.TTLInterval = time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		dbs: map[string]*sql.DB{}, seen: map[string]bool{}, dirty: map[string]bool{},
		writeIdentities: make(map[string][]*writeIdentity),
		ready:           make(chan struct{}), client: &http.Client{Timeout: 5 * time.Minute},
		ctx: ctx, cancel: cancel,
	}
	s.adminServer.s = s
	s.Store = &lro.Store{Table: "fs_operations", Lock: &s.mu, DB: s.db}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	for _, p := range projects {
		if err := s.loadSeenLocked(p); err != nil {
			s.closeDBs()
			s.mu.Unlock()
			return nil, fmt.Errorf("load Firestore state for %s: %w", p, err)
		}
	}
	s.mu.Unlock()
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.containerLabels())
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.exportLoop()
	}()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.ttlLoop()
	}()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.adminLoop()
	}()
	return s, nil
}

func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindFirestore}
}

// KindFirestore labels the emulator's container.
const KindFirestore = "firestore"

func (s *Service) containerName() string { return "gcp-local-firestore-" + s.stateKey }

// loadSeenLocked reads a project's known databases.
func (s *Service) loadSeenLocked(project string) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	rows, err := db.Query(`SELECT database FROM fs_seen`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		s.seen[name] = true
	}
	return rows.Err()
}

// db returns a project's database. Callers hold s.mu.
func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, migrationKey, migrations); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

func (s *Service) closeDBs() error {
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// Close saves every database's data, then stops the emulator.
func (s *Service) Close() error {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
	s.deliveries.Wait()
	if addr := s.emulatorAddr(); addr != "" {
		s.exportAll(false)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.opts.Runtime.Stop(ctx, s.containerName())
		cancel()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeDBs()
}

// emulatorAddr is the running emulator's host:port, or "".
func (s *Service) emulatorAddr() string {
	select {
	case <-s.ready:
		return s.addr
	default:
		return ""
	}
}

// wait starts the emulator if it isn't yet, waits for it, and returns its
// address or why it isn't running.
func (s *Service) wait(ctx context.Context) (string, error) {
	s.requested.Store(true)
	s.startOnce.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.ctx.Err() != nil { // closing: Close may be waiting on wg
			s.startErr = errors.New("gcp-local is stopping")
			close(s.ready)
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.start()
		}()
	})
	select {
	case <-s.ready:
		if s.startErr != nil {
			return "", s.startErr
		}
		return s.addr, nil
	case <-ctx.Done():
		return "", errors.New("Firestore is still starting. The first start pulls the emulator image, which can take a few minutes")
	}
}

// start pulls the image, starts the emulator, imports the saved data and
// registers the triggers.
func (s *Service) start() {
	addr, err := s.startEmulator()
	if err != nil {
		if s.ctx.Err() == nil {
			log.Printf("firestore: %v", err)
		}
		s.startErr = fmt.Errorf("Firestore isn't running: %v", err)
		close(s.ready)
		return
	}
	s.registerAll(addr)
	s.addr = addr
	close(s.ready)
}

func (s *Service) startEmulator() (string, error) {
	rt := s.opts.Runtime
	if rt == nil {
		return "", errors.New("no container runtime is set up")
	}
	var pullLog bytes.Buffer
	if err := rt.Pull(s.ctx, s.opts.Image, &pullLog); err != nil {
		return "", fmt.Errorf("the emulator image %s couldn't be pulled: %v", s.opts.Image, err)
	}
	args := []string{"--host=0.0.0.0", "--port=" + emulatorPort}
	if s.opts.EventsHost != "" {
		args = append(args, "--functions_emulator="+s.opts.EventsHost)
	}
	addr, err := rt.Start(s.ctx, containers.Container{
		Image: s.opts.Image, Name: s.containerName(), Port: emulatorPort,
		// Java runs as the container's first process, so it gets the stop
		// signal (the image's launcher script would swallow it).
		Command: []string{"java", "-Duser.language=en", "-cp", emulatorJar, "com.google.cloud.datastore.emulator.firestore.CloudFirestore"},
		Args:    args,
		Mounts:  map[string]string{s.stateDir: stateMount},
		User:    fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), // exports belong to the user
		Labels:  s.containerLabels(),
	})
	if err != nil {
		return "", fmt.Errorf("the emulator couldn't start: %v", err)
	}
	backstop := time.NewTimer(2 * time.Minute)
	defer backstop.Stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		if res, err := s.client.Get("http://" + addr + "/"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case <-tick.C:
		case <-backstop.C:
			return "", errors.New("the emulator didn't answer within 2 minutes")
		case <-s.ctx.Done():
			return "", s.ctx.Err()
		}
	}
	if err := s.checkMount(addr); err != nil {
		return "", err
	}
	s.importAll(addr)
	if err := s.reloadRules(addr); err != nil {
		return "", err
	}
	return addr, nil
}

// checkMount makes sure exports reach the state directory: Docker skips a
// host folder it isn't allowed to share and mounts an empty one instead.
func (s *Service) checkMount(addr string) error {
	dir := filepath.Join(s.stateDir, "firestore-check")
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := s.emulatorCall(addr, "projects/gcp-local:export", map[string]string{
		"database": "projects/gcp-local/databases/(default)", "export_directory": stateMount + "/firestore-check", "export_name": "check",
	}); err == nil {
		if _, err := os.Stat(filepath.Join(dir, "check")); err == nil {
			return nil
		}
	}
	return fmt.Errorf("Docker didn't share %s with the emulator, so its data couldn't be saved. Allow that folder in Docker's file sharing settings", s.stateDir)
}

// emulatorCall posts to the emulator's own API (/emulator/v1/...).
func (s *Service) emulatorCall(addr, path string, body any) error {
	data, _ := json.Marshal(body)
	res, err := s.client.Post("http://"+addr+"/emulator/v1/"+path, "application/json", bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		var e struct{ Error struct{ Message string } }
		if json.Unmarshal(msg, &e) == nil && e.Error.Message != "" {
			return errors.New(e.Error.Message)
		}
		return fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

// ---- Saving data ----

// exportDir is where a database's exports live:
// projects/{project}/firestore/{database}/export-{n}.
func (s *Service) exportDir(database string) (string, bool) {
	p := strings.Split(database, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "databases" || gcplocal.ValidateProjectID(p[1]) != nil || !validDatabaseID(p[3]) {
		return "", false
	}
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, p[1]), "firestore", p[3]), true
}

// latestExport returns a database's newest complete export: its metadata
// file, relative to the state directory.
func (s *Service) latestExport(database string) string {
	dir, ok := s.exportDir(database)
	if !ok {
		return ""
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "export-") {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, n := range names {
		meta := filepath.Join(dir, n, n+".overall_export_metadata")
		if _, err := os.Stat(meta); err == nil {
			rel, _ := filepath.Rel(s.stateDir, meta)
			return rel
		}
	}
	return ""
}

func (s *Service) importAll(addr string) {
	s.mu.Lock()
	var names []string
	for name := range s.seen {
		names = append(names, name)
	}
	s.mu.Unlock()
	for _, name := range names {
		meta := s.latestExport(name)
		if meta == "" {
			continue
		}
		if err := s.emulatorCall(addr, name+":import", map[string]string{
			"database": name, "export_directory": stateMount + "/" + filepath.ToSlash(meta),
		}); err != nil {
			log.Printf("firestore: load %s: %v", name, err)
		}
	}
}

// export saves one database's data, and removes its older exports.
func (s *Service) export(addr, database string) error {
	dir, ok := s.exportDir(database)
	if !ok {
		return fmt.Errorf("invalid database name %q", database)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Names sort by time; the newest complete one is loaded.
	name := fmt.Sprintf("export-%020d", time.Now().UnixNano())
	rel, _ := filepath.Rel(s.stateDir, dir)
	if err := s.emulatorCall(addr, database+":export", map[string]string{
		"database": database, "export_directory": stateMount + "/" + filepath.ToSlash(rel), "export_name": name,
	}); err != nil {
		return err
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "export-") && e.Name() < name {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
	return nil
}

// exportAll saves the databases written since their last export, or all
// known ones.
func (s *Service) exportAll(onlyDirty bool) {
	addr := s.emulatorAddr()
	if addr == "" {
		return
	}
	s.mu.Lock()
	var names []string
	for name := range s.seen {
		if !onlyDirty || s.dirty[name] {
			names = append(names, name)
		}
		delete(s.dirty, name)
	}
	s.mu.Unlock()
	for _, name := range names {
		if err := s.export(addr, name); err != nil {
			log.Printf("firestore: save %s: %v", name, err)
			s.mu.Lock()
			s.dirty[name] = true // try again later
			s.mu.Unlock()
		}
	}
}

// exportLoop saves written databases shortly after each write.
func (s *Service) exportLoop() {
	t := time.NewTicker(s.opts.ExportDelay)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.exportAll(true)
		case <-s.ctx.Done():
			return
		}
	}
}

// touch records a request to a database (projects/P/databases/D): it may
// hold data, and a write means it needs saving.
func (s *Service) touch(database string, write bool) {
	if _, ok := s.exportDir(database); !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if write {
		s.dirty[database] = true
	}
	if s.seen[database] {
		return
	}
	project := strings.Split(database, "/")[1]
	db, err := s.db(project)
	if err != nil {
		return
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO fs_seen (database) VALUES (?)`, database); err == nil {
		s.seen[database] = true
	}
}

// forget drops a deleted database's data: in the emulator and on disk.
func (s *Service) forget(database string) {
	s.mu.Lock()
	delete(s.dirty, database)
	s.mu.Unlock()
	if addr := s.emulatorAddr(); addr != "" {
		req, _ := http.NewRequest(http.MethodDelete, "http://"+addr+"/emulator/v1/"+database+"/documents", nil)
		if res, err := s.client.Do(req); err == nil {
			res.Body.Close()
		}
	}
	if dir, ok := s.exportDir(database); ok {
		os.RemoveAll(dir)
	}
}
