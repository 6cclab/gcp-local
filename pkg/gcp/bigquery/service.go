// Package bigquery runs goccy/bigquery-emulator (BigQuery's REST API, with
// GoogleSQL run on SQLite) in Docker behind gcp-local's BigQuery port, and
// mends what it gets wrong for client libraries and Terraform.
//
// The emulator serves one project, so each project gets its own container,
// started by the project's first request, with its database in the
// project's state directory: datasets, tables, rows and jobs survive a
// restart. gcp-local adds what the emulator drops or lacks:
//
//   - a dataset's access list (dataset IAM is built on it; the emulator
//     ignores changes to it), its times, full id, self link and etag;
//   - table and routine IAM policies, and row-level access on direct reads;
//   - int64 fields sent as numbers, as Terraform sends them (the emulator
//     takes only strings);
//   - writes one at a time per project: the emulator's SQLite fails writes
//     that overlap ("sqlite3: interrupted");
//   - paths without /bigquery/v2, which the Node.js client sends when it
//     reads BIGQUERY_EMULATOR_HOST;
//   - projects.list and projects.getServiceAccount.
package bigquery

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
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/local"

	storagepb "cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"github.com/google/uuid"
	"google.golang.org/grpc"
)

// DefaultImage is the emulator image, pinned so every run uses the same
// emulator.
const DefaultImage = "ghcr.io/goccy/bigquery-emulator:0.8.1"

// restPort is the emulator's REST port in its container.
const restPort = "9050"

// KindBigQuery labels the emulators' containers.
const KindBigQuery = "bigquery"

// dataMount is where a project's state directory for BigQuery is mounted.
const dataMount = "/data"

const migrationKey = "bigquery"

// migrations is the BigQuery schema. Append new steps; never edit old ones.
var migrations = []string{`
CREATE TABLE bigquery_datasets (
	dataset  TEXT PRIMARY KEY,
	access   TEXT NOT NULL,    -- the access list, as JSON
	created  INTEGER NOT NULL, -- ms since the epoch
	modified INTEGER NOT NULL
);
`, `
CREATE TABLE bigquery_loads (
	job_id      TEXT PRIMARY KEY,
	source_uris TEXT NOT NULL -- the load's own sourceUris, as JSON
);
`, policiesMigration, adminMigration, routinesMigration}

// Options wires the service to the rest of gcp-local.
type Options struct {
	Runtime containers.Runtime
	// Image replaces DefaultImage.
	Image string
	// Env is the emulators' environment: STORAGE_EMULATOR_HOST, pointing
	// at this service's own port, so load and extract jobs reach Cloud
	// Storage through it (see loads.go).
	Env map[string]string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// NewID supplies opaque IDs for BigQuery resources and streams.
	NewID func() string
	// TransferCaller supplies the saved transfer owner's IAM identity when a run starts.
	TransferCaller func(context.Context, string) context.Context
	// Client sends the calls to the emulators and to Cloud Storage; nil
	// means a plain client with a 10 minute timeout.
	Client *http.Client
}

// Service is the emulators and what gcp-local adds to them.
type Service struct {
	opts           Options
	stateDir       string
	stateKey       string
	linkedDatasets func(string) ([]LinkedDataset, error)
	datasetNames   sync.Mutex
	client         *http.Client
	grpc           *grpc.Server
	admin          *adminStore
	adminHandler   http.Handler

	mu         sync.Mutex
	dbs        map[string]*sql.DB
	emulators  map[string]*emulator  // by project
	storageURL string                // gcp-local's Cloud Storage
	loads      map[string]loadSource // by one-off bucket, while their load runs
	uploads    map[string]*upload    // resumable uploads, by id

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// emulator is a project's container.
type emulator struct {
	ready       chan struct{} // closed once it answers, or failed to start (err set)
	addr        string
	storageAddr string
	err         error
	// writes go one at a time; reads go alongside each other.
	writes sync.RWMutex
}

// Open opens the service. A project's emulator starts with its first
// request.
func Open(stateDir string, opts Options) (*Service, error) {
	if opts.Image == "" {
		opts.Image = DefaultImage
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewID == nil {
		opts.NewID = uuid.NewString
	}
	// Queries can run long; a request's own context bounds it too.
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts: opts, stateDir: stateDir, stateKey: local.StateKey(stateDir),
		client: client,
		dbs:    map[string]*sql.DB{}, emulators: map[string]*emulator{}, loads: map[string]loadSource{}, uploads: map[string]*upload{},
		ctx: ctx, cancel: cancel,
	}
	s.grpc = grpc.NewServer(grpc.MaxRecvMsgSize(maxStorageMessage), grpc.MaxSendMsgSize(maxStorageMessage))
	storagepb.RegisterBigQueryReadServer(s.grpc, &storageRead{service: s, streams: map[string]readPartition{}})
	storagepb.RegisterBigQueryWriteServer(s.grpc, &storageWrite{service: s, streams: map[string]*writeStream{}})
	s.admin = &adminStore{s: s}
	adminHandler, err := s.admin.register()
	if err != nil {
		cancel()
		s.grpc.Stop()
		return nil, err
	}
	s.adminHandler = adminHandler
	if opts.Runtime != nil {
		opts.Runtime.StopAll(ctx, s.containerLabels()) // leftovers from an earlier run
	}
	return s, nil
}

func (s *Service) containerLabels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: KindBigQuery}
}

func (s *Service) containerName(project string) string {
	return "gcp-local-bigquery-" + s.stateKey + "-" + project
}

// Close stops the emulators.
func (s *Service) Close() error {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.grpc.Stop()
	s.wg.Wait()
	if s.opts.Runtime != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.opts.Runtime.StopAll(ctx, s.containerLabels())
		cancel()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// projectDB returns a project's database.
func (s *Service) projectDB(project string) (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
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
	if err := iampolicy.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

// emulatorFor returns a project's emulator, starting it if needed, once it
// answers.
func (s *Service) emulatorFor(ctx context.Context, project string) (*emulator, error) {
	s.mu.Lock()
	em, ok := s.emulators[project]
	if !ok {
		if s.ctx.Err() != nil { // closing: Close may be waiting on wg
			s.mu.Unlock()
			return nil, errors.New("gcp-local is stopping")
		}
		em = &emulator{ready: make(chan struct{})}
		s.emulators[project] = em
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			em.addr, em.err = s.start(project)
			if em.err == nil {
				em.storageAddr, _ = s.opts.Runtime.HostPort(s.ctx, s.containerName(project), storageGRPCPort)
			}
			if em.err != nil {
				if s.ctx.Err() == nil {
					log.Printf("bigquery: %s: %v", project, em.err)
				}
				// The next request tries again (Docker may be back).
				s.mu.Lock()
				delete(s.emulators, project)
				s.mu.Unlock()
			}
			close(em.ready)
		}()
	}
	s.mu.Unlock()
	select {
	case <-em.ready:
		if em.err != nil {
			return nil, fmt.Errorf("BigQuery isn't running for %s: %v", project, em.err)
		}
		return em, nil
	case <-ctx.Done():
		return nil, errors.New("BigQuery is still starting. The first start pulls the emulator image, which can take a few minutes")
	}
}

// start pulls the image and starts a project's emulator, and returns its
// address once it answers.
func (s *Service) start(project string) (string, error) {
	rt := s.opts.Runtime
	if rt == nil {
		return "", errors.New("no container runtime is set up")
	}
	var pullLog bytes.Buffer
	if err := rt.Pull(s.ctx, s.opts.Image, &pullLog); err != nil {
		return "", fmt.Errorf("the emulator image %s couldn't be pulled: %v", s.opts.Image, err)
	}
	dir := filepath.Join(gcplocal.ProjectDir(s.stateDir, project), "bigquery")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	addr, err := rt.Start(s.ctx, containers.Container{
		Image: s.opts.Image, Name: s.containerName(project), Port: restPort,
		ExtraPorts: []string{storageGRPCPort},
		Args:       []string{"--project=" + project, "--port=" + restPort, "--database=" + dataMount + "/bigquery.db"},
		Mounts:     map[string]string{dir: dataMount},
		User:       fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), // the data belongs to the user
		Env:        s.opts.Env,
		Labels:     s.containerLabels(),
	})
	if err != nil {
		return "", fmt.Errorf("the emulator couldn't start: %v", err)
	}
	// Waiting on another process is real time; poll until it answers.
	backstop := time.NewTimer(2 * time.Minute)
	defer backstop.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if res, err := s.client.Get("http://" + addr + "/bigquery/v2/projects/" + project + "/datasets"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return addr, nil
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
}

// reply is an answer from the emulator.
type reply struct {
	status int
	header http.Header
	body   []byte
}

// forward sends a request to the emulator. path includes /bigquery/v2;
// contentType defaults to JSON when there's a body.
func (s *Service) forward(ctx context.Context, em *emulator, method, path, rawQuery, contentType string, body []byte) (*reply, error) {
	u := "http://" + em.addr + path
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	} else if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	return &reply{status: res.StatusCode, header: res.Header, body: b}, nil
}

// ServeHTTP serves BigQuery's REST API, under /bigquery/v2 or without it,
// and its uploads (load jobs from a local file) under /upload/bigquery/v2.
// Anything else is an emulator's call to Cloud Storage.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
		s.grpc.ServeHTTP(w, r)
		return
	}
	if isAdminREST(r) {
		s.adminHandler.ServeHTTP(w, r)
		return
	}
	prefix := ""
	switch p := r.URL.Path; {
	case strings.HasPrefix(p, "/bigquery/v2/"):
		prefix = "/bigquery/v2"
	case strings.HasPrefix(p, "/upload/bigquery/v2/"):
		prefix = "/upload/bigquery/v2"
	case p == "/projects" || strings.HasPrefix(p, "/projects/"):
	default:
		s.serveStorage(w, r)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, prefix)
	rt, ok := parseRoute(path)
	if !ok {
		writeError(w, notFound("gcp-local doesn't emulate %s %s.", r.Method, r.URL.Path))
		return
	}
	base := "http://" + r.Host
	if rt.kind == kindProjects {
		s.listProjects(w, r)
		return
	}
	if err := gcplocal.ValidateProjectID(rt.project); err != nil {
		writeError(w, &apiError{http.StatusBadRequest, "invalid", err.Error()})
		return
	}
	if rt.kind == kindServiceAccount {
		writeJSON(w, http.StatusOK, map[string]any{
			"kind":  "bigquery#getServiceAccountResponse",
			"email": "bq-" + gcplocal.ProjectNumber(rt.project) + "@bigquery-encryption.iam.gserviceaccount.com",
		})
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, &apiError{http.StatusBadRequest, "invalid", err.Error()})
		return
	}
	creatingDataset := rt.kind == kindDatasets && r.Method == http.MethodPost
	if creatingDataset {
		unlock := s.LockDatasetNames()
		defer unlock()
	}
	datasets, err := s.linked(rt.project)
	if err != nil {
		writeError(w, err)
		return
	}
	for _, ds := range datasets {
		if ds.ID == rt.dataset {
			linkedResponse(w, r, rt, base, ds)
			return
		}
	}
	if creatingDataset {
		var req struct{ DatasetReference struct{ DatasetID string } }
		if json.Unmarshal(body, &req) == nil {
			for _, ds := range datasets {
				if ds.ID == req.DatasetReference.DatasetID {
					writeError(w, &apiError{http.StatusConflict, "duplicate", "Already Exists: Dataset " + rt.project + ":" + ds.ID})
					return
				}
			}
		}
	}
	jobs := "/projects/" + rt.project + "/jobs"
	if r.Method == http.MethodPost && ((prefix != "/upload/bigquery/v2" && path == jobs) || path == "/projects/"+rt.project+"/queries") {
		body, err = s.rewriteQueryReads(r.Context(), rt.project, body, path == jobs)
		if err != nil {
			writeError(w, err)
			return
		}
		body, err = rewriteLinkedQuery(rt.project, body, path == jobs, datasets)
		if err != nil {
			writeError(w, &apiError{http.StatusBadRequest, "invalidQuery", err.Error()})
			return
		}
	}
	em, err := s.emulatorFor(r.Context(), rt.project)
	if err != nil {
		writeError(w, &apiError{http.StatusServiceUnavailable, "backendError", err.Error()})
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		em.writes.RLock()
		defer em.writes.RUnlock()
	} else {
		em.writes.Lock()
		defer em.writes.Unlock()
	}
	h := handler{s: s, em: em, rt: rt, r: r, body: body, base: base, upstream: "/bigquery/v2" + path,
		method: r.Method, query: r.URL.RawQuery, ctype: r.Header.Get("Content-Type")}
	if prefix == "/upload/bigquery/v2" {
		h.upstream = prefix + path
	}
	var res *reply
	switch {
	case rt.table != "" && strings.HasPrefix(path, "/"+tableResource(rt.project, rt.dataset, rt.table)+"/rowAccessPolicies"):
		res, err = h.rowAccessPolicies(strings.TrimPrefix(path, "/"+tableResource(rt.project, rt.dataset, rt.table)+"/rowAccessPolicies"))
	case rt.dataset != "" && (path == strings.TrimSuffix("/"+h.routineResource(""), "/") || strings.HasPrefix(path, "/"+h.routineResource(""))) && rt.kind != kindIAM:
		switch {
		case path == strings.TrimSuffix("/"+h.routineResource(""), "/") && r.Method == http.MethodGet:
			res, err = h.listRoutines()
		default:
			res, err = h.routineRequest(strings.TrimPrefix(path, "/"+h.routineResource("")))
		}

	case rt.kind == kindIAM:
		res, err = h.iam()
	case rt.kind == kindDatasets && r.Method == http.MethodPost:
		res, err = h.insertDataset()
	case rt.kind == kindDatasets && r.Method == http.MethodGet:
		res, err = h.listDatasets(datasets)
	case rt.kind == kindDataset && r.Method == http.MethodGet:
		res, err = h.getDataset()
	case rt.kind == kindDataset && (r.Method == http.MethodPatch || r.Method == http.MethodPut):
		res, err = h.updateDataset()
	case rt.kind == kindDataset && r.Method == http.MethodDelete:
		res, err = h.deleteDataset()
	case rt.table != "" && strings.HasSuffix(path, "/data") && r.Method == http.MethodGet:
		res, err = h.listTableData()
	case rt.kind == kindTable && r.Method == http.MethodDelete:
		res, err = h.deleteTable()
	case rt.kind == kindOther && r.Method == http.MethodPost && rt.table != "" && strings.HasSuffix(path, "/insertAll"):
		res, err = h.insertAll()
	case path == jobs && prefix == "/upload/bigquery/v2" && r.URL.Query().Get("uploadType") == "resumable":
		res, err = h.resumable()
	case rt.kind == kindOther && r.Method == http.MethodPost && path == jobs && prefix == "/upload/bigquery/v2":
		res, err = h.insertUpload()
	case rt.kind == kindOther && r.Method == http.MethodPost && path == jobs:
		h.body = paramStrings(h.body)
		res, err = h.insertJob()
	case rt.kind == kindOther && r.Method == http.MethodPost && path == "/projects/"+rt.project+"/queries":
		h.body = paramStrings(h.body)
		res, err = h.pass()
	case rt.kind == kindOther && r.Method == http.MethodGet && (path == jobs || strings.HasPrefix(path, jobs+"/")):
		if res, err = h.pass(); err == nil && res.status == http.StatusOK {
			res, err = h.withJobs(res)
		}
	case (rt.kind == kindTables && r.Method == http.MethodPost) || (rt.kind == kindTable && (r.Method == http.MethodPatch || r.Method == http.MethodPut)):
		h.body = int64Strings(h.body)
		if res, err = h.pass(); err == nil {
			res = withTables(res)
		}
	case rt.kind == kindTable || rt.kind == kindTables:
		if res, err = h.pass(); err == nil {
			res = withTables(res)
		}
	default:
		res, err = h.pass()
	}
	if err != nil {
		var ae *apiError
		if !errors.As(err, &ae) {
			err = &apiError{http.StatusBadGateway, "backendError", "BigQuery's emulator didn't answer: " + err.Error()}
		}
		writeError(w, err)
		return
	}
	if res.status == http.StatusInternalServerError && bytes.Contains(res.body, []byte(`"unsupported bigquery.`)) {
		// The emulator lacks the method and the proxy has no implementation.
		writeError(w, &apiError{http.StatusNotImplemented, "notImplemented", fmt.Sprintf("gcp-local doesn't emulate %s %s.", r.Method, r.URL.Path)})
		return
	}
	if r.Method == http.MethodDelete && res.status == http.StatusOK && len(bytes.TrimSpace(res.body)) == 0 {
		res.status = http.StatusNoContent // as BigQuery answers a delete
	}
	for _, k := range []string{"Content-Type", "Location", "Range"} { // Location and Range: resumable uploads
		if v := res.header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(res.status)
	w.Write(rewriteLinks(res.body, base))
}

func (s *Service) listProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		writeError(w, err)
		return
	}
	list := []map[string]any{}
	for _, p := range projects {
		list = append(list, map[string]any{
			"kind": "bigquery#project", "id": p, "numericId": gcplocal.ProjectNumber(p),
			"projectReference": map[string]any{"projectId": p}, "friendlyName": p,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"kind": "bigquery#projectList", "projects": list, "totalItems": len(list)})
}

// handler is one request on its way to a project's emulator.
type handler struct {
	s    *Service
	em   *emulator
	rt   route
	r    *http.Request
	body []byte
	base string
	// upstream is the emulator's path for the request: /bigquery/v2/...,
	// or /upload/bigquery/v2/... for an upload. method, query and ctype
	// are the request's, unless a handler sends the emulator another.
	upstream, method, query, ctype string
}

// pass sends the request to the emulator, with its body as it is now.
func (h *handler) pass() (*reply, error) {
	return h.s.forward(h.r.Context(), h.em, h.method, h.upstream, h.query, h.ctype, h.body)
}

func (h *handler) now() int64 { return h.s.opts.Now().UnixMilli() }

func (h *handler) insertDataset() (*reply, error) {
	var ds map[string]any
	if err := json.Unmarshal(int64Strings(h.body), &ds); err != nil {
		return nil, &apiError{http.StatusBadRequest, "invalid", "The dataset isn't valid JSON: " + err.Error()}
	}
	ref, _ := ds["datasetReference"].(map[string]any)
	id, _ := ref["datasetId"].(string)
	access := defaultAccess()
	if a, ok := ds["access"]; ok {
		access, _ = json.Marshal(a)
	}
	if loc, _ := ds["location"].(string); loc == "" {
		ds["location"] = "US"
	}
	h.body, _ = json.Marshal(ds)
	res, err := h.pass()
	if err == nil && res.status == http.StatusInternalServerError && bytes.Contains(res.body, []byte("is already created")) {
		// BigQuery answers 409, which clients take for "exists" (Python's
		// exists_ok); a 500 they retry for minutes.
		return nil, &apiError{http.StatusConflict, "duplicate", "Already Exists: Dataset " + h.rt.project + ":" + id}
	}
	if err != nil || res.status != http.StatusOK {
		return res, err
	}
	now := h.now()
	meta := datasetMeta{Access: access, Created: now, Modified: now}
	if err := h.saveMeta(id, meta); err != nil {
		return nil, err
	}
	return h.withDataset(res, id, meta)
}

func (h *handler) getDataset() (*reply, error) {
	res, err := h.pass()
	if err != nil || res.status != http.StatusOK {
		return res, err
	}
	meta, err := h.meta(h.rt.dataset)
	if err != nil {
		return nil, err
	}
	return h.withDataset(res, h.rt.dataset, meta)
}

func (h *handler) updateDataset() (*reply, error) {
	var ds map[string]any
	if err := json.Unmarshal(int64Strings(h.body), &ds); err != nil {
		return nil, &apiError{http.StatusBadRequest, "invalid", "The dataset isn't valid JSON: " + err.Error()}
	}
	h.body, _ = json.Marshal(ds)
	res, err := h.pass()
	if err != nil || res.status != http.StatusOK {
		return res, err
	}
	meta, err := h.meta(h.rt.dataset)
	if err != nil {
		return nil, err
	}
	if a, ok := ds["access"]; ok {
		meta.Access, _ = json.Marshal(a)
	}
	meta.Modified = h.now()
	if err := h.saveMeta(h.rt.dataset, meta); err != nil {
		return nil, err
	}
	return h.withDataset(res, h.rt.dataset, meta)
}

func (h *handler) listDatasets(linked []LinkedDataset) (*reply, error) {
	res, err := h.pass()
	if err != nil || res.status != http.StatusOK {
		return res, err
	}
	var list map[string]any
	if err := json.Unmarshal(res.body, &list); err != nil {
		return res, nil
	}
	items, _ := list["datasets"].([]any)
	for _, it := range items {
		if ds, ok := it.(map[string]any); ok {
			fillListedDataset(ds, h.rt.project)
		}
	}
	for _, ds := range linked {
		items = append(items, ds.resource(h.rt.project, h.base))
	}
	if len(linked) > 0 {
		list["datasets"] = items
	}
	list["kind"] = "bigquery#datasetList"
	res.body, _ = json.Marshal(list)
	return res, nil
}

func (h *handler) deleteDataset() (*reply, error) {
	// Its tables' policies go with it; list them while they exist.
	var tables []string
	if h.r.URL.Query().Get("deleteContents") == "true" {
		ls, err := h.s.forward(h.r.Context(), h.em, http.MethodGet, "/bigquery/v2/projects/"+h.rt.project+"/datasets/"+h.rt.dataset+"/tables", "maxResults=100000", "", nil)
		if err == nil && ls.status == http.StatusOK {
			var list struct {
				Tables []struct {
					TableReference struct{ TableID string } `json:"tableReference"`
				} `json:"tables"`
			}
			json.Unmarshal(ls.body, &list)
			for _, t := range list.Tables {
				tables = append(tables, t.TableReference.TableID)
			}
		}
	}
	res, err := h.pass()
	if err != nil || res.status >= 300 {
		return res, err
	}
	db, err := h.s.projectDB(h.rt.project)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM bigquery_datasets WHERE dataset = ?`, h.rt.dataset); err != nil {
		return nil, err
	}
	prefix := "projects/" + h.rt.project + "/datasets/" + h.rt.dataset + "/"
	if _, err := db.Exec(`DELETE FROM bigquery_routines WHERE substr(name,1,length(?))=?`, prefix, prefix); err != nil {
		return nil, err
	}

	if _, err := db.Exec(`DELETE FROM bigquery_row_policies WHERE substr(resource,1,length(?))=?`, prefix, prefix); err != nil {
		return nil, err
	}
	for _, t := range tables {
		iampolicy.Delete(db, tableResource(h.rt.project, h.rt.dataset, t))
	}
	return res, nil
}

// insertAll streams rows, with their keys in the case of the table's
// columns.
func (h *handler) insertAll() (*reply, error) {
	t, err := h.s.forward(h.r.Context(), h.em, http.MethodGet, "/bigquery/v2/projects/"+h.rt.project+"/datasets/"+h.rt.dataset+"/tables/"+h.rt.table, "", "", nil)
	if err == nil && t.status == http.StatusOK {
		var tbl struct {
			Schema struct{ Fields []field } `json:"schema"`
		}
		if json.Unmarshal(t.body, &tbl) == nil {
			h.body = rowsInSchemaCase(h.body, tbl.Schema.Fields)
		}
	}
	return h.pass()
}

func (h *handler) deleteTable() (*reply, error) {
	res, err := h.pass()
	if err != nil || res.status >= 300 {
		return res, err
	}
	db, err := h.s.projectDB(h.rt.project)
	if err != nil {
		return nil, err
	}
	resource := tableResource(h.rt.project, h.rt.dataset, h.rt.table)
	if _, err := db.Exec(`DELETE FROM bigquery_row_policies WHERE substr(resource,1,length(?))=?`, resource+"/", resource+"/"); err != nil {
		return nil, err
	}
	return res, iampolicy.Delete(db, resource)
}

func tableResource(project, dataset, table string) string {
	return "projects/" + project + "/datasets/" + dataset + "/tables/" + table
}

// withDataset fills the emulator's dataset with what gcp-local keeps.
func (h *handler) withDataset(res *reply, dataset string, meta datasetMeta) (*reply, error) {
	var ds map[string]any
	if err := json.Unmarshal(res.body, &ds); err != nil {
		return res, nil
	}
	fillDataset(ds, h.rt.project, dataset, meta, h.base)
	res.body, _ = json.Marshal(ds)
	return res, nil
}

// meta returns what gcp-local keeps of a dataset. A dataset it hasn't
// seen (made with a CREATE SCHEMA query) gets the default access list,
// recorded now.
func (h *handler) meta(dataset string) (datasetMeta, error) {
	db, err := h.s.projectDB(h.rt.project)
	if err != nil {
		return datasetMeta{}, err
	}
	var m datasetMeta
	var access string
	err = db.QueryRow(`SELECT access, created, modified FROM bigquery_datasets WHERE dataset = ?`, dataset).Scan(&access, &m.Created, &m.Modified)
	if errors.Is(err, sql.ErrNoRows) {
		now := h.now()
		m = datasetMeta{Access: defaultAccess(), Created: now, Modified: now}
		return m, h.saveMeta(dataset, m)
	}
	m.Access = json.RawMessage(access)
	return m, err
}

func (h *handler) saveMeta(dataset string, m datasetMeta) error {
	db, err := h.s.projectDB(h.rt.project)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO bigquery_datasets (dataset, access, created, modified) VALUES (?, ?, ?, ?)
		ON CONFLICT (dataset) DO UPDATE SET access = excluded.access, modified = excluded.modified`,
		dataset, string(m.Access), m.Created, m.Modified)
	return err
}

// ---- Errors ----

type apiError struct {
	Code    int
	Reason  string
	Message string
}

func (e *apiError) Error() string { return e.Message }

func notFound(format string, args ...any) error {
	return &apiError{http.StatusNotFound, "notFound", fmt.Sprintf(format, args...)}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// writeError answers in BigQuery's error shape.
func writeError(w http.ResponseWriter, err error) {
	var ae *apiError
	if !errors.As(err, &ae) {
		ae = &apiError{http.StatusInternalServerError, "internalError", err.Error()}
	}
	writeJSON(w, ae.Code, map[string]any{"error": map[string]any{
		"code": ae.Code, "message": ae.Message,
		"errors": []map[string]any{{"message": ae.Message, "domain": "global", "reason": ae.Reason}},
	}})
}

// ---- Summaries, for the console ----

// DatasetSummary is a dataset, as gcp-local recorded it.
type DatasetSummary struct {
	ID      string
	Access  int // entries in its access list
	Created time.Time
}

// Summaries lists the datasets gcp-local has recorded for a project,
// without starting its emulator: those made through the API, and any made
// by a query once read through it.
func (s *Service) Summaries(project string) ([]DatasetSummary, error) {
	db, err := s.projectDB(project)
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT dataset, access, created FROM bigquery_datasets ORDER BY dataset`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DatasetSummary
	for rows.Next() {
		var id, access string
		var created int64
		if err := rows.Scan(&id, &access, &created); err != nil {
			return nil, err
		}
		var entries []json.RawMessage
		json.Unmarshal([]byte(access), &entries)
		out = append(out, DatasetSummary{ID: id, Access: len(entries), Created: time.UnixMilli(created).UTC()})
	}
	return out, rows.Err()
}
