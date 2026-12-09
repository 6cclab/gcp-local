// Package database runs Firebase's Realtime Database emulator in Docker
// behind gcp-local's Realtime Database port, with data that survives
// restarts and security rules that apply.
//
// Reads, writes and listeners are the emulator's own, over the REST API
// (/path.json?ns=NAME) and the WebSocket protocol (/.ws?ns=NAME) the Firebase
// SDKs use; gcp-local proxies them. The emulator is a jar that Google
// publishes for the Firebase CLI. It isn't in the Cloud SDK image, so
// gcp-local downloads it once into its home, checks its SHA-256, and runs it
// in the image the Firestore service uses, which has Java.
//
// The emulator starts with the first request, so a stack that doesn't use
// the Realtime Database doesn't pay for it. Each database (a "namespace",
// named in the ns query parameter or the first label of the Host) is saved
// as one JSON file under its project's state directory a few seconds after a
// write and when gcp-local stops, and loaded when the emulator starts.
package database

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
)

// DefaultImage has Java, which the emulator needs. It's the image the
// Firestore service uses, so one image serves both.
const DefaultImage = firestore.DefaultImage

const (
	emulatorPort = "9000"
	jarMount     = "/emulator"
	// startWait caps how long a request waits for the emulator to start.
	startWait = 3 * time.Minute
)

// KindDatabase labels the emulator's container.
const KindDatabase = "database"

// Instance is a database the stack knows of, with the rules deployed to it.
type Instance struct {
	Project, Name string
	// Rules is the {"rules": {...}} document, or empty.
	Rules json.RawMessage
}

// Options wires the service to the rest of gcp-local.
type Options struct {
	Runtime containers.Runtime
	// Image replaces DefaultImage.
	Image string
	// DefaultProject is the project that holds a database no instance names
	// (and the database a request with no ns uses).
	DefaultProject string
	// Instances lists the databases of every project, with their rules. They
	// are saved and given their rules even before a request names them.
	Instances func() []Instance
	// CacheDir is where the emulator jar is kept; empty means "cache" in the
	// gcp-local home.
	CacheDir string
	// JarURL and JarSHA256 replace the emulator download. Tests set them.
	JarURL, JarSHA256 string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// ExportDelay is how soon after a write the data is saved; zero means 5s.
	ExportDelay time.Duration
}

// Service is the Realtime Database emulator.
type Service struct {
	opts     Options
	stateDir string
	stateKey string
	tracker  *tracker
	client   *http.Client

	// ready closes once the emulator answers (addr set) or fails to start
	// (startErr set).
	startOnce sync.Once
	requested atomic.Bool
	ready     chan struct{}
	addr      string
	startErr  error

	exportMu sync.Mutex        // one export at a time
	saved    map[string][]byte // database -> the data last written to its file

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Open opens the service. The emulator starts with the first request.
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
	if opts.CacheDir == "" {
		opts.CacheDir = filepath.Join(gcplocal.Home(), "cache")
	}
	if opts.JarURL == "" {
		opts.JarURL, opts.JarSHA256 = JarURL, JarSHA256
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		tracker: newTracker(opts.Now, opts.ExportDelay), client: &http.Client{Timeout: 5 * time.Minute},
		ready: make(chan struct{}), saved: map[string][]byte{}, ctx: ctx, cancel: cancel,
	}
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.containerLabels())
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.exportLoop()
	}()
	return s, nil
}

func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindDatabase}
}

func (s *Service) containerName() string { return "gcp-local-database-" + s.stateKey }

// Close saves every database, then stops the emulator.
func (s *Service) Close() error {
	s.cancel()
	s.wg.Wait()
	if addr := s.emulatorAddr(); addr != "" {
		s.exportAll(addr, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.opts.Runtime.Stop(ctx, s.containerName())
		cancel()
	}
	return nil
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
		return "", errors.New("The Realtime Database emulator is still starting. The first start downloads it and pulls the emulator image, which can take a few minutes")
	}
}

// start gets the jar and the image, starts the emulator, loads the saved
// data and gives each database its rules.
func (s *Service) start() {
	addr, err := s.startEmulator()
	if err != nil {
		if s.ctx.Err() == nil {
			log.Printf("database: %v", err)
		}
		s.startErr = fmt.Errorf("The Realtime Database emulator isn't running: %v", err)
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
	jar, err := ensureJar(s.ctx, &http.Client{}, s.opts.CacheDir, s.opts.JarURL, s.opts.JarSHA256)
	if err != nil {
		return "", err
	}
	var pullLog bytes.Buffer
	if err := rt.Pull(s.ctx, s.opts.Image, &pullLog); err != nil {
		return "", fmt.Errorf("the emulator image %s couldn't be pulled: %v", s.opts.Image, err)
	}
	addr, err := rt.Start(s.ctx, containers.Container{
		Image: s.opts.Image, Name: s.containerName(), Port: emulatorPort,
		// Java runs as the container's first process, so it gets the stop signal.
		Command: []string{"java", "-Duser.language=en", "-jar", jarMount + "/" + jar},
		Args:    []string{"--host", "0.0.0.0", "--port", emulatorPort},
		Mounts:  map[string]string{s.opts.CacheDir: jarMount + ":ro"},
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
		// Any answer means it's listening.
		if res, err := s.client.Get("http://" + addr + "/.json?shallow=true&ns=gcp-local-ready"); err == nil {
			res.Body.Close()
			break
		}
		select {
		case <-tick.C:
		case <-backstop.C:
			return "", errors.New("the emulator didn't answer within 2 minutes")
		case <-s.ctx.Done():
			return "", s.ctx.Err()
		}
	}
	s.importAll(addr)
	for _, in := range s.instances() {
		if len(in.Rules) > 0 {
			if err := s.putRules(addr, in.Name, in.Rules); err != nil {
				log.Printf("database: rules for %s: %v", in.Name, err)
			}
		}
	}
	return addr, nil
}

// call sends the emulator a request as its owner, which skips the rules.
func (s *Service) call(addr, method, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(context.Background(), method, "http://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer owner")
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		var e struct{ Error string }
		if json.Unmarshal(out, &e) == nil && e.Error != "" {
			return nil, errors.New(e.Error)
		}
		return nil, fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func (s *Service) putRules(addr, ns string, rules []byte) error {
	_, err := s.call(addr, http.MethodPut, "/.settings/rules.json?ns="+url.QueryEscape(ns), rules)
	return err
}

// SetRules applies a database's rules to the emulator. When the emulator
// hasn't been asked for yet it does nothing: the rules are given at start,
// from Instances.
func (s *Service) SetRules(ns string, rules json.RawMessage) error {
	if !s.requested.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), startWait)
	defer cancel()
	addr, err := s.wait(ctx)
	if err != nil {
		return err
	}
	return s.putRules(addr, ns, rules)
}

func (s *Service) instances() []Instance {
	if s.opts.Instances == nil {
		return nil
	}
	return s.opts.Instances()
}

// ---- Saving data ----

// projectFor is the project whose state directory holds a database: the one
// whose instance it is, else the project it's named for, else the default.
func projectFor(ns string, instances []Instance, projects []string, def string) string {
	for _, in := range instances {
		if in.Name == ns {
			return in.Project
		}
	}
	if contains(projects, ns) {
		return ns
	}
	return def
}

// dataFile is where a database's data is kept.
func (s *Service) dataFile(project, ns string) string {
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, project), "database", ns+".json")
}

// export saves one database's data, or removes its file when it has none.
func (s *Service) export(addr, project, ns string) error {
	data, err := s.call(addr, http.MethodGet, "/.json?ns="+url.QueryEscape(ns), nil)
	if err != nil {
		return err
	}
	data = bytes.TrimSpace(data)
	path := s.dataFile(project, ns)
	if len(data) == 0 || string(data) == "null" {
		delete(s.saved, ns)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if bytes.Equal(s.saved[ns], data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".part"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	s.saved[ns] = data
	return nil
}

// exportAll saves the databases named, or every one known: those seen in
// requests and those of the stack's instances.
func (s *Service) exportAll(addr string, names []string) {
	s.exportMu.Lock()
	defer s.exportMu.Unlock()
	instances := s.instances()
	projects, _ := gcplocal.ListProjects(s.stateDir)
	if names == nil {
		names = s.tracker.all()
		for _, in := range instances {
			if !contains(names, in.Name) {
				names = append(names, in.Name)
			}
		}
	}
	for _, ns := range names {
		project := projectFor(ns, instances, projects, s.opts.DefaultProject)
		if gcplocal.ValidateProjectID(project) != nil {
			continue
		}
		if err := s.export(addr, project, ns); err != nil {
			log.Printf("database: save %s: %v", ns, err)
			s.tracker.touch(ns, true) // try again later
		}
	}
}

// importAll loads the saved data of every project.
func (s *Service) importAll(addr string) {
	projects, _ := gcplocal.ListProjects(s.stateDir)
	for _, project := range projects {
		files, _ := filepath.Glob(filepath.Join(gcplocal.ProjectDir(s.stateDir, project), "database", "*.json"))
		sort.Strings(files)
		for _, f := range files {
			ns := strings.TrimSuffix(filepath.Base(f), ".json")
			if !namespacePattern.MatchString(ns) {
				continue
			}
			data, err := os.ReadFile(f)
			if err == nil {
				_, err = s.call(addr, http.MethodPut, "/.json?ns="+url.QueryEscape(ns), data)
			}
			if err != nil {
				log.Printf("database: load %s: %v", ns, err)
				continue
			}
			s.tracker.touch(ns, false)
			s.saved[ns] = bytes.TrimSpace(data)
		}
	}
}

// exportLoop saves written databases shortly after each write.
func (s *Service) exportLoop() {
	t := time.NewTicker(max(s.opts.ExportDelay/2, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-t.C:
			s.exportDue()
		case <-s.ctx.Done():
			return
		}
	}
}

// exportDue saves the databases that are due.
func (s *Service) exportDue() {
	addr := s.emulatorAddr()
	if addr == "" {
		return
	}
	if names := s.tracker.due(); len(names) > 0 {
		s.exportAll(addr, names)
	}
}

// ---- Serving ----

type addrKey struct{}

// Handler serves the port: every request goes to the emulator, which starts
// with the first one.
func (s *Service) Handler() http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: pr.In.Context().Value(addrKey{}).(string)})
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeError(w, http.StatusBadGateway, "The Realtime Database emulator didn't answer: "+err.Error())
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ns := namespaceOf(r)
		if ns == "" {
			ns = s.opts.DefaultProject
		}
		if ns == "" {
			writeError(w, http.StatusBadRequest, "Name the database in the ns query parameter, or in the host (NAME.localhost).")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), startWait)
		addr, err := s.wait(ctx)
		cancel()
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		// The emulator takes the database from ns, so a request that names it
		// in the Host, or not at all, gets it there.
		r2 := r
		if r.URL.Query().Get("ns") == "" {
			r2 = r.Clone(r.Context())
			if r2.URL.RawQuery != "" {
				r2.URL.RawQuery += "&"
			}
			r2.URL.RawQuery += "ns=" + url.QueryEscape(ns)
		}
		if namespacePattern.MatchString(ns) {
			if isWebSocket(r) {
				defer s.tracker.open(ns)()
			} else {
				s.tracker.touch(ns, isWrite(r))
			}
		}
		proxy.ServeHTTP(w, r2.WithContext(context.WithValue(r.Context(), addrKey{}, addr)))
	})
}

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
