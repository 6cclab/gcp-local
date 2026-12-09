// Package datastore runs Google's Firestore emulator in Datastore mode in
// Docker behind gcp-local's Datastore port, with data that survives
// restarts.
//
// Entities, queries and transactions are the emulator's own, served over
// gRPC (what Google's client libraries use, through DATASTORE_EMULATOR_HOST)
// and REST; gcp-local proxies them. The emulator starts with the first
// request, so a stack that doesn't use Datastore doesn't pay for it. Each
// project's data is exported under its state directory a few seconds after a
// write and when gcp-local stops, and imported when the emulator starts.
// This is the same arrangement as the Firestore service.
package datastore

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
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/emulatorexport"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/local"
)

// DefaultImage is the Cloud SDK image with the Firestore emulator, which
// runs in Datastore mode. It's the image the Firestore service uses, so one
// image serves both.
const DefaultImage = "gcr.io/google.com/cloudsdktool/google-cloud-cli:594.0.1-emulators"

const (
	emulatorJar  = "/google-cloud-sdk/platform/cloud-firestore-emulator/cloud-firestore-emulator.jar"
	emulatorPort = "8080"
	stateMount   = "/state" // where the state directory is mounted in the container
)

// Options wires the service to the rest of gcp-local.
type Options struct {
	Runtime         containers.Runtime
	Now             func() time.Time
	SkipIndexChecks bool
	Storage         emulatorexport.Storage
	Events          *firestore.Service
	// Image replaces DefaultImage.
	Image string
	// ExportDelay is how soon after a write the data is saved; zero means 5s.
	ExportDelay time.Duration
}

// Service is the Datastore emulator.
type Service struct {
	opts     Options
	stateDir string
	stateKey string

	mu         sync.Mutex
	tickMu     sync.Mutex
	commitMu   sync.Mutex
	snapshotMu sync.Mutex
	dbs        map[string]*sql.DB
	ops        *lro.Store
	seen       map[string]bool // projects that hold data: written, or saved before
	dirty      map[string]bool // projects written since their last export

	// The emulator: ready closes once it answers (addr set) or fails to
	// start (startErr set).
	startOnce sync.Once
	requested atomic.Bool // something asked for the emulator
	ready     chan struct{}
	addr      string
	startErr  error
	client    *http.Client

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Open opens the service. The emulator starts with the first request, which
// waits for it.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Image == "" {
		opts.Image = DefaultImage
	}
	if opts.ExportDelay == 0 {
		opts.ExportDelay = 5 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		seen: map[string]bool{}, dirty: map[string]bool{},
		ready: make(chan struct{}), client: &http.Client{Timeout: 5 * time.Minute},
		ctx: ctx, cancel: cancel, dbs: make(map[string]*sql.DB),
	}
	s.ops = &lro.Store{Table: "ds_operations", ProjectScoped: true, Lock: &s.mu, DB: s.db}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		cancel()
		return nil, err
	}
	for _, p := range projects {
		if s.latestExport(p) != "" {
			s.seen[p] = true
		}
		entries, _ := os.ReadDir(filepath.Join(gcplocal.ProjectDir(stateDir, p), "datastore", "databases"))
		for _, entry := range entries {
			key := dataKey(p, entry.Name())
			if entry.IsDir() && s.latestExport(key) != "" {
				s.seen[key] = true
			}
		}
	}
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
		s.adminLoop()
	}()
	return s, nil
}

// KindDatastore labels the emulator's container.
const KindDatastore = "datastore"

func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindDatastore}
}

func (s *Service) containerName() string { return "gcp-local-datastore-" + s.stateKey }

// Close saves every project's data, then stops the emulator.
func (s *Service) Close() error {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
	if s.emulatorAddr() != "" {
		s.exportAll(false)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.opts.Runtime.Stop(ctx, s.containerName())
		cancel()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	return errors.Join(errs...)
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
		return "", errors.New("Datastore is still starting. The first start pulls the emulator image, which can take a few minutes")
	}
}

// start pulls the image, starts the emulator and imports the saved data.
func (s *Service) start() {
	addr, err := s.startEmulator()
	if err != nil {
		if s.ctx.Err() == nil {
			log.Printf("datastore: %v", err)
		}
		s.startErr = fmt.Errorf("Datastore isn't running: %v", err)
		close(s.ready)
		return
	}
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
	addr, err := rt.Start(s.ctx, containers.Container{
		Image: s.opts.Image, Name: s.containerName(), Port: emulatorPort,
		// Java runs as the container's first process, so it gets the stop
		// signal (the image's launcher script would swallow it).
		Command: []string{"java", "-Duser.language=en", "-cp", emulatorJar, "com.google.cloud.datastore.emulator.firestore.CloudFirestore"},
		Args:    []string{"--host=0.0.0.0", "--port=" + emulatorPort, "--database-mode=datastore-mode"},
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
	return addr, nil
}

// checkMount makes sure exports reach the state directory: Docker skips a
// host folder it isn't allowed to share and mounts an empty one instead.
func (s *Service) checkMount(addr string) error {
	dir := filepath.Join(s.stateDir, "datastore-check")
	os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := s.emulatorCall(addr, "projects/gcp-local:export", map[string]string{
		"database": database("gcp-local"), "export_directory": stateMount + "/datastore-check", "export_name": "check",
	}); err == nil {
		if _, err := os.Stat(filepath.Join(dir, "check")); err == nil {
			return nil
		}
	}
	return fmt.Errorf("Docker didn't share %s with the emulator, so its data couldn't be saved. Allow that folder in Docker's file sharing settings", s.stateDir)
}

// database is how the emulator's export and import calls name a project's
// default database in Datastore mode.
func database(key string) string {
	project, id, _ := strings.Cut(key, "/")
	return "projects/" + project + "/databases/" + id
}

var namedDatabase = regexp.MustCompile(`^[a-z][a-z0-9-]{2,61}[a-z0-9]$`)

func dataKey(project, id string) string {
	if id == "" || id == "(default)" {
		return project
	}
	return project + "/" + id
}

func emulatorDataPath(key, method string) string {
	project, id, _ := strings.Cut(key, "/")
	if id == "" {
		return "projects/" + project + ":" + method
	}
	return database(key) + ":" + method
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

// exportDir is where a project's exports live:
// projects/{project}/datastore/export-{n}.
func (s *Service) exportDir(key string) (string, bool) {
	project, id, _ := strings.Cut(key, "/")
	if gcplocal.ValidateProjectID(project) != nil {
		return "", false
	}
	dir := filepath.Join(gcplocal.ProjectDir(s.stateDir, project), "datastore")
	if id != "" {
		if !namedDatabase.MatchString(id) {
			return "", false
		}
		dir = filepath.Join(dir, "databases", id)
	}
	return dir, true
}

// latestExport returns a project's newest complete export: its metadata
// file, relative to the state directory.
func (s *Service) latestExport(project string) string {
	dir, ok := s.exportDir(project)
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
	for _, project := range names {
		meta := s.latestExport(project)
		if meta == "" {
			continue
		}
		if err := s.emulatorCall(addr, emulatorDataPath(project, "import"), map[string]string{
			"database": database(project), "export_directory": stateMount + "/" + filepath.ToSlash(meta),
		}); err != nil {
			log.Printf("datastore: load %s: %v", project, err)
		}
	}
}

// export saves one project's data, and removes its older exports.
func (s *Service) export(addr, project string) error {
	dir, ok := s.exportDir(project)
	if !ok {
		return fmt.Errorf("invalid project %q", project)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Names sort by time; the newest complete one is loaded.
	name := fmt.Sprintf("export-%020d", time.Now().UnixNano())
	rel, _ := filepath.Rel(s.stateDir, dir)
	if err := s.emulatorCall(addr, emulatorDataPath(project, "export"), map[string]string{
		"database": database(project), "export_directory": stateMount + "/" + filepath.ToSlash(rel), "export_name": name,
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

// exportAll saves the projects written since their last export, or all
// known ones.
func (s *Service) exportAll(onlyDirty bool) {
	s.snapshotMu.Lock()
	defer s.snapshotMu.Unlock()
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
			log.Printf("datastore: save %s: %v", name, err)
			s.mu.Lock()
			s.dirty[name] = true // try again later
			s.mu.Unlock()
		}
	}
}

// exportLoop saves written projects shortly after each write.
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

// touch records a write to a project: it holds data now, and needs saving.
func (s *Service) touch(project string) {
	if _, ok := s.exportDir(project); !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[project] = true
	s.dirty[project] = true
}
