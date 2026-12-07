// Package firebaseauth runs the Firebase Authentication emulator in Docker
// behind gcp-local's Auth port, with accounts that survive restarts.
//
// The emulator is the Firebase CLI's own (see tools.go for how it's
// installed), so sign-up, sign-in, ID tokens, the Admin SDK's account calls
// and the emulator's REST endpoints behave as the emulator does; gcp-local
// proxies them. It starts with the first request, so a stack that doesn't use
// Auth doesn't pay for it.
//
// Accounts and the emulator config are kept per project, in the files
// `firebase emulators:export` writes for Auth (accounts.json, config.json),
// under the project's state directory: saved a few seconds after a write and
// when gcp-local stops, and loaded when the emulator starts. Requests that
// name no project (what the client SDKs send) use the default project, as
// the emulator's --project.
package firebaseauth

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
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/local"
)

const (
	emulatorPort = "9099"
	// startWait caps how long a request waits for the emulator to start.
	startWait = 3 * time.Minute
	// KindAuth labels the emulator's container.
	KindAuth = "auth"
)

// Options wires the service to the rest of gcp-local.
type Options struct {
	Runtime containers.Runtime
	// Image replaces DefaultImage.
	Image string
	// DefaultProject is the emulator's project: requests that name none use it.
	DefaultProject string
	// CacheDir is where firebase-tools is installed; empty means "cache" in
	// the gcp-local home.
	CacheDir string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// SaveDelay is how soon after a write a project's accounts are saved;
	// zero means 5s.
	SaveDelay time.Duration
}

// Service is the Firebase Authentication emulator.
type Service struct {
	opts     Options
	stateDir string
	stateKey string
	client   *http.Client

	startOnce sync.Once
	ready     chan struct{} // closed once addr or startErr is set
	addr      string
	startErr  error

	mu    sync.Mutex
	seen  map[string]bool      // projects requests have named
	dirty map[string]time.Time // project -> first unsaved write

	saveMu sync.Mutex        // one save at a time
	saved  map[string][]byte // file path -> what was last written to it

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed atomic.Bool
}

// Open opens the service. The emulator starts with the first request.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Image == "" {
		opts.Image = DefaultImage
	}
	if opts.SaveDelay == 0 {
		opts.SaveDelay = 5 * time.Second
	}
	if opts.CacheDir == "" {
		opts.CacheDir = filepath.Join(gcplocal.Home(), "cache")
	}
	if gcplocal.ValidateProjectID(opts.DefaultProject) != nil {
		return nil, fmt.Errorf("the Auth emulator needs a default project, not %q", opts.DefaultProject)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir), client: &http.Client{Timeout: time.Minute},
		ready: make(chan struct{}), seen: map[string]bool{}, dirty: map[string]time.Time{}, saved: map[string][]byte{},
		ctx: ctx, cancel: cancel,
	}
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.containerLabels())
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.saveLoop()
	}()
	return s, nil
}

func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindAuth}
}

func (s *Service) containerName() string { return "gcp-local-auth-" + s.stateKey }

// Close saves every project's accounts, then stops the emulator.
func (s *Service) Close() error {
	s.closed.Store(true)
	s.cancel()
	s.wg.Wait()
	if addr := s.emulatorAddr(); addr != "" {
		s.saveAll(addr, s.projects())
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
	s.startOnce.Do(func() {
		if s.closed.Load() {
			s.startErr = errors.New("gcp-local is stopping")
			close(s.ready)
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			addr, err := s.start()
			if err != nil {
				if s.ctx.Err() == nil {
					log.Printf("auth: %v", err)
				}
				s.startErr = fmt.Errorf("The Firebase Auth emulator isn't running: %v", err)
			}
			s.addr = addr
			close(s.ready)
		}()
	})
	select {
	case <-s.ready:
		if s.startErr != nil {
			return "", s.startErr
		}
		return s.addr, nil
	case <-ctx.Done():
		return "", errors.New("The Firebase Auth emulator is still starting. The first start installs firebase-tools and pulls a Node.js image, which can take a few minutes")
	}
}

// start installs firebase-tools if needed, starts the emulator and loads
// the saved accounts.
func (s *Service) start() (string, error) {
	rt := s.opts.Runtime
	if rt == nil {
		return "", errors.New("no container runtime is set up")
	}
	var pullLog bytes.Buffer
	if err := rt.Pull(s.ctx, s.opts.Image, &pullLog); err != nil {
		return "", fmt.Errorf("the image %s couldn't be pulled: %v", s.opts.Image, err)
	}
	tools, err := ensureTools(s.ctx, rt, s.opts.CacheDir, s.opts.Image, s.containerName()+"-install")
	if err != nil {
		return "", err
	}
	addr, err := rt.Start(s.ctx, containers.Container{
		Image: s.opts.Image, Name: s.containerName(), Port: emulatorPort,
		// node runs as the container's first process, so it gets the stop signal.
		Command: []string{"node", cliPath, "emulators:start", "--only", "auth", "--project", s.opts.DefaultProject, "--config", toolsMount + "/firebase.json"},
		Mounts:  map[string]string{tools: toolsMount + ":ro"},
		// No update check, no prompts, and no probe for a GCE metadata server
		// (the CLI looks for credentials it doesn't need for emulators).
		Env:    map[string]string{"NO_UPDATE_NOTIFIER": "1", "CI": "true", "METADATA_SERVER_DETECTION": "none"},
		Labels: s.containerLabels(),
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
	s.loadAll(addr)
	return addr, nil
}

// call sends the emulator a request as its owner, which the Admin SDK does too.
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
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, res.Status, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// ---- Saving accounts ----

func (s *Service) authDir(project string) string {
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, project), "auth")
}

// save writes one project's accounts and config, and removes the accounts
// file when it has none.
func (s *Service) save(addr, project string) error {
	accounts, err := s.call(addr, http.MethodGet, "/identitytoolkit.googleapis.com/v1/projects/"+project+"/accounts:batchGet?maxResults=-1", nil)
	if err != nil {
		return err
	}
	config, err := s.call(addr, http.MethodGet, "/emulator/v1/projects/"+project+"/config", nil)
	if err != nil {
		return err
	}
	var list struct {
		Users []json.RawMessage `json:"users"`
	}
	if err := json.Unmarshal(accounts, &list); err != nil {
		return fmt.Errorf("the emulator's account list: %v", err)
	}
	dir := s.authDir(project)
	if len(list.Users) == 0 {
		path := filepath.Join(dir, "accounts.json")
		delete(s.saved, path)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	} else if err := s.write(filepath.Join(dir, "accounts.json"), accounts); err != nil {
		return err
	}
	return s.write(filepath.Join(dir, "config.json"), config)
}

// write saves data to path unless that's what it last wrote there.
func (s *Service) write(path string, data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(s.saved[path], data) {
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
	s.saved[path] = data
	return nil
}

// saveAll saves the projects named. One that fails is tried again later.
func (s *Service) saveAll(addr string, projects []string) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	for _, p := range projects {
		if err := s.save(addr, p); err != nil {
			log.Printf("auth: save %s: %v", p, err)
			s.touch(p, true)
		}
	}
}

// loadAll loads every project's saved config and accounts.
func (s *Service) loadAll(addr string) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	projects, _ := gcplocal.ListProjects(s.stateDir)
	for _, p := range projects {
		dir := s.authDir(p)
		loaded := false
		for _, f := range []struct{ name, method, path string }{
			{"config.json", http.MethodPatch, "/emulator/v1/projects/" + p + "/config"},
			{"accounts.json", http.MethodPost, "/identitytoolkit.googleapis.com/v1/projects/" + p + "/accounts:batchCreate"},
		} {
			path := filepath.Join(dir, f.name)
			data, err := os.ReadFile(path)
			if os.IsNotExist(err) {
				continue
			}
			if err == nil {
				_, err = s.call(addr, f.method, f.path, data)
			}
			if err != nil {
				log.Printf("auth: load %s: %v", path, err)
				continue
			}
			s.saved[path] = bytes.TrimSpace(data)
			loaded = true
		}
		if loaded {
			s.touch(p, false)
		}
	}
}

// touch records a request for a project, and a write to it.
func (s *Service) touch(project string, write bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[project] = true
	if _, ok := s.dirty[project]; write && !ok {
		s.dirty[project] = s.opts.Now()
	}
}

// projects lists every project requests have named, in order.
func (s *Service) projects() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for p := range s.seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// due returns the projects whose writes are old enough to save, and clears
// their marks.
func (s *Service) due() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for p, since := range s.dirty {
		if s.opts.Now().Sub(since) >= s.opts.SaveDelay {
			out = append(out, p)
			delete(s.dirty, p)
		}
	}
	sort.Strings(out)
	return out
}

func (s *Service) saveLoop() {
	t := time.NewTicker(max(s.opts.SaveDelay/2, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-t.C:
			if addr := s.emulatorAddr(); addr != "" {
				if projects := s.due(); len(projects) > 0 {
					s.saveAll(addr, projects)
				}
			}
		case <-s.ctx.Done():
			return
		}
	}
}

// ---- Serving ----

// projectInPath finds the project a request names: /v1/projects/P/…,
// /v2/projects/P/…, /emulator/v1/projects/P/….
var projectInPath = regexp.MustCompile(`/projects/([^/:]+)`)

// projectOf is the project a request acts on: the one in its path, else the
// emulator's default project.
func (s *Service) projectOf(r *http.Request) string {
	if m := projectInPath.FindStringSubmatch(r.URL.Path); m != nil {
		return m[1]
	}
	return s.opts.DefaultProject
}

func isWrite(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

type addrKey struct{}

// Handler serves the port: every request goes to the emulator, which starts
// with the first one.
func (s *Service) Handler() http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: pr.In.Context().Value(addrKey{}).(string)})
			pr.Out.Host = pr.In.Host
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeError(w, http.StatusBadGateway, "The Firebase Auth emulator didn't answer: "+err.Error())
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), startWait)
		addr, err := s.wait(ctx)
		cancel()
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		if p := s.projectOf(r); gcplocal.ValidateProjectID(p) == nil {
			s.touch(p, isWrite(r))
		}
		proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), addrKey{}, addr)))
	})
}

// writeError answers in the shape of the emulator's own errors.
func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg}})
}
