package bigquery

// The proxy against a fake emulator, in-process: what local-stack keeps
// beside the emulator, what it sends it, and how it starts one per project.
// The real emulator is in docker_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"local-stack/pkg/containers"
	"local-stack/pkg/containers/containerstest"
	"local-stack/pkg/localstack"
)

// fakeEmulator is just enough of goccy/bigquery-emulator: datasets and
// tables in memory, kept as sent, except that a dataset's access list is
// never returned (the real one drops changes to it). It records what it
// was sent.
type fakeEmulator struct {
	mu       sync.Mutex
	project  string
	datasets map[string]map[string]any
	tables   map[string]map[string]any   // "dataset/table"
	rows     map[string][]map[string]any // a table's rows, by "dataset/table"
	got      []string                    // "METHOD path body"
	ctypes   []string                    // each request's Content-Type
	// When turn is set, each write waits for a token from it, after
	// reporting on arrived; inFlight and maxInFlight count overlapping writes.
	turn        chan struct{}
	arrived     chan struct{}
	inFlight    int
	maxInFlight int
	// storage is where the emulator reads a load's files (STORAGE_EMULATOR_HOST);
	// loaded is what it read, by source URI.
	storage string
	loaded  map[string]string
	hashes  []string // the X-Goog-Hash each read got
}

func (f *fakeEmulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Method != http.MethodGet {
		f.mu.Lock()
		f.inFlight++
		f.maxInFlight = max(f.maxInFlight, f.inFlight)
		turn := f.turn
		f.mu.Unlock()
		if turn != nil {
			f.arrived <- struct{}{}
			<-turn
		}
		defer func() { f.mu.Lock(); f.inFlight--; f.mu.Unlock() }()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, r.Method+" "+r.URL.Path+" "+string(body))
	f.ctypes = append(f.ctypes, r.Header.Get("Content-Type"))
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/bigquery/v2/projects/"+f.project+"/"), "/")
	reply := func(v any) { w.Header().Set("Content-Type", "application/json"); json.NewEncoder(w).Encode(v) }
	missing := func(what string) {
		w.WriteHeader(http.StatusNotFound)
		reply(map[string]any{"error": map[string]any{"code": 404, "message": what + " is not found"}})
	}
	var in map[string]any
	json.Unmarshal(body, &in)
	if strings.HasPrefix(r.URL.Path, "/upload/") {
		// An upload's answer: the job, without a status, as the emulator's.
		id := regexp.MustCompile(`"jobId":"([^"]*)"`).FindSubmatch(body)
		if id == nil {
			reply(map[string]any{"selfLink": "http://0.0.0.0:9050" + r.URL.Path})
			return
		}
		reply(map[string]any{"jobReference": map[string]any{"jobId": string(id[1])}})
		return
	}
	switch {
	case len(parts) == 3 && parts[2] == "routines":
		w.WriteHeader(http.StatusInternalServerError)
		reply(map[string]any{"error": map[string]any{"code": 500, "message": "unsupported bigquery.routines.list"}})
	case parts[0] == "datasets" && len(parts) == 1 && r.Method == http.MethodGet:
		list := []any{}
		for id := range f.datasets {
			list = append(list, map[string]any{"datasetReference": map[string]any{"projectId": f.project, "datasetId": id}, "id": id})
		}
		reply(map[string]any{"datasets": list})
	case parts[0] == "datasets" && len(parts) == 1 && r.Method == http.MethodPost:
		id := in["datasetReference"].(map[string]any)["datasetId"].(string)
		delete(in, "access")
		in["id"] = id
		f.datasets[id] = in
		reply(in)
	case parts[0] == "datasets" && len(parts) == 2:
		ds, ok := f.datasets[parts[1]]
		if !ok {
			missing("dataset " + parts[1])
			return
		}
		switch r.Method {
		case http.MethodPatch:
			for k, v := range in {
				if k != "access" {
					ds[k] = v
				}
			}
		case http.MethodDelete:
			delete(f.datasets, parts[1])
			return // 200, no body, as the emulator answers
		}
		reply(ds)
	case parts[0] == "datasets" && len(parts) == 5 && parts[4] == "insertAll":
		// Rows whose keys the schema lacks fail, as the emulator's do.
		key := parts[1] + "/" + parts[3]
		cols := schemaOf(f.tables[key])
		var errs []any
		for i, r := range in["rows"].([]any) {
			row := r.(map[string]any)["json"].(map[string]any)
			if !fitsSchema(cols, row) {
				errs = append(errs, map[string]any{"index": i, "errors": []any{map[string]any{"message": "no such field"}}})
				continue
			}
			f.rows[key] = append(f.rows[key], row)
		}
		reply(map[string]any{"insertErrors": errs})
	case parts[0] == "datasets" && len(parts) == 5 && parts[4] == "data":
		key := parts[1] + "/" + parts[3]
		cols := schemaOf(f.tables[key])
		var rows []any
		for _, r := range f.rows[key] {
			rows = append(rows, map[string]any{"f": encodeCells(cols, r)})
		}
		reply(map[string]any{"rows": rows, "totalRows": fmt.Sprint(len(rows))})
	case parts[0] == "datasets" && len(parts) == 3 && r.Method == http.MethodPost:
		if _, ok := f.datasets[parts[1]]; !ok {
			missing("dataset " + parts[1])
			return
		}
		ref, _ := in["tableReference"].(map[string]any)
		if _, ok := f.tables[parts[1]+"/"+ref["tableId"].(string)]; ok {
			w.WriteHeader(http.StatusConflict)
			reply(map[string]any{"error": map[string]any{"code": 409, "message": "table is already created"}})
			return
		}
		f.tables[parts[1]+"/"+ref["tableId"].(string)] = in
		reply(in)
	case parts[0] == "datasets" && len(parts) == 3 && r.Method == http.MethodGet:
		list := []any{}
		for k := range f.tables {
			if d, t, _ := strings.Cut(k, "/"); d == parts[1] {
				list = append(list, map[string]any{"tableReference": map[string]any{"tableId": t}})
			}
		}
		reply(map[string]any{"tables": list})
	case parts[0] == "datasets" && len(parts) == 4:
		key := parts[1] + "/" + parts[3]
		t, ok := f.tables[key]
		if !ok {
			missing("table " + parts[3])
			return
		}
		if r.Method == http.MethodDelete {
			delete(f.tables, key)
			delete(f.rows, key)
			return
		}
		reply(t)
	case parts[0] == "jobs" && len(parts) == 1 && r.Method == http.MethodPost:
		// A load reads its files before the job is answered, as the emulator's does.
		load, _ := in["configuration"].(map[string]any)["load"].(map[string]any)
		uris, _ := load["sourceUris"].([]any)
		for _, u := range uris {
			bucket, object, _ := strings.Cut(strings.TrimPrefix(u.(string), "gs://"), "/")
			res, err := http.Get(f.storage + "/storage/v1/b/" + bucket + "/o/" + url.PathEscape(object) + "?alt=media")
			if err == nil {
				b, _ := io.ReadAll(res.Body)
				res.Body.Close()
				f.loaded[u.(string)] = string(b)
				f.hashes = append(f.hashes, res.Header.Get("X-Goog-Hash"))
			}
		}
		in["statistics"] = map[string]any{"creationTime": "1796397616"}
		reply(in)
	case parts[0] == "jobs" && len(parts) == 2:
		reply(map[string]any{"jobReference": map[string]any{"jobId": parts[1]}, "statistics": map[string]any{"creationTime": "1796397616"},
			"configuration": map[string]any{"load": map[string]any{"sourceUris": []string{"gs://ls-load-0123/o.csv"}}}})
	default:
		reply(map[string]any{"selfLink": "http://0.0.0.0:9050" + r.URL.Path})
	}
}

// schemaOf is a table's columns, as it was created.
func schemaOf(table map[string]any) []column {
	raw, _ := json.Marshal(table["schema"])
	var s struct{ Fields []column }
	json.Unmarshal(raw, &s)
	return s.Fields
}

func fitsSchema(cols []column, row map[string]any) bool {
	for k, v := range row {
		i := slices.IndexFunc(cols, func(c column) bool { return c.Name == k })
		if i < 0 {
			return false
		}
		if sub, ok := v.(map[string]any); ok && !fitsSchema(cols[i].Fields, sub) {
			return false
		}
	}
	return true
}

// encodeCells is a row as tabledata.list answers it: values as strings,
// records as {f}, repeated fields as [{v}].
func encodeCells(cols []column, row map[string]any) []any {
	var out []any
	for _, c := range cols {
		out = append(out, map[string]any{"v": encodeCell(c, row[c.Name], repeated(c))})
	}
	return out
}

func encodeCell(c column, v any, list bool) any {
	switch {
	case v == nil:
		return nil
	case list:
		var items []any
		for _, e := range v.([]any) {
			items = append(items, map[string]any{"v": encodeCell(c, e, false)})
		}
		return items
	case c.Type == "RECORD":
		return map[string]any{"f": encodeCells(c.Fields, v.(map[string]any))}
	}
	return fmt.Sprint(v)
}

type fixture struct {
	t     *testing.T
	svc   *Service
	srv   *httptest.Server
	rt    *containerstest.Runtime
	dir   string
	clock time.Time

	mu        sync.Mutex
	emulators map[string]*fakeEmulator // by project
}

func newFixture(t *testing.T) *fixture {
	f := &fixture{t: t, rt: containerstest.New(), dir: t.TempDir(), clock: time.UnixMilli(1_000_000), emulators: map[string]*fakeEmulator{}}
	f.rt.Handler = func(c containers.Container) http.Handler {
		project := ""
		for _, a := range c.Args {
			if p, ok := strings.CutPrefix(a, "--project="); ok {
				project = p
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		em := &fakeEmulator{project: project, datasets: map[string]map[string]any{}, tables: map[string]map[string]any{}, rows: map[string][]map[string]any{}, loaded: map[string]string{}}
		if f.srv != nil {
			em.storage = f.srv.URL // the emulators reach Cloud Storage through the service
		}
		f.emulators[project] = em
		return em
	}
	svc, err := Open(f.dir, Options{Runtime: f.rt, Env: map[string]string{"STORAGE_EMULATOR_HOST": "http://host.docker.internal:9001"}, Now: func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.clock
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.svc = svc
	f.srv = httptest.NewServer(svc)
	t.Cleanup(func() { f.srv.Close(); svc.Close() })
	return f
}

func (f *fixture) emulator(project string) *fakeEmulator {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.emulators[project]
}

func (f *fixture) step(d time.Duration) {
	f.mu.Lock()
	f.clock = f.clock.Add(d)
	f.mu.Unlock()
}

// do sends a request and decodes a JSON answer into a map.
func (f *fixture) do(method, path, body string) (int, map[string]any) {
	f.t.Helper()
	req, _ := http.NewRequest(method, f.srv.URL+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestDatasets(t *testing.T) {
	f := newFixture(t)
	base := "/bigquery/v2/projects/shop-one/datasets"

	// Terraform sends int64s as numbers, and no access list.
	code, ds := f.do("POST", base, `{"datasetReference":{"projectId":"shop-one","datasetId":"d"},"defaultTableExpirationMs":3600000}`)
	if code != http.StatusOK {
		t.Fatalf("insert: %d %v", code, ds)
	}
	em := f.emulator("shop-one")
	if sent := em.got[len(em.got)-1]; !strings.Contains(sent, `"defaultTableExpirationMs":"3600000"`) || !strings.Contains(sent, `"location":"US"`) {
		t.Errorf("the emulator was sent %s", sent)
	}
	for k, want := range map[string]any{"id": "shop-one:d", "creationTime": "1000000", "lastModifiedTime": "1000000", "selfLink": f.srv.URL + base + "/d", "location": "US"} {
		if ds[k] != want {
			t.Errorf("insert: %s = %v, want %v", k, ds[k], want)
		}
	}
	if b, _ := json.Marshal(ds["access"]); string(b) != string(defaultAccess()) {
		t.Errorf("insert: access = %s", b)
	}

	// The emulator ignores a new access list; local-stack keeps it.
	f.step(time.Second)
	access := `[{"role":"READER","userByEmail":"ana@example.com"}]`
	if code, out := f.do("PATCH", base+"/d", `{"access":`+access+`,"description":"Shop"}`); code != http.StatusOK || out["description"] != "Shop" {
		t.Fatalf("patch: %d %v", code, out)
	}
	_, got := f.do("GET", base+"/d", "")
	if b, _ := json.Marshal(got["access"]); string(b) != access {
		t.Errorf("get after patch: access = %s", b)
	}
	if got["creationTime"] != "1000000" || got["lastModifiedTime"] != "1001000" {
		t.Errorf("times after patch: %v, %v", got["creationTime"], got["lastModifiedTime"])
	}
	if got["etag"] == ds["etag"] {
		t.Error("etag didn't change with the patch")
	}

	// A dataset local-stack didn't create (a CREATE SCHEMA query) gets the defaults.
	em.mu.Lock()
	em.datasets["made"] = map[string]any{"datasetReference": map[string]any{"projectId": "shop-one", "datasetId": "made"}, "id": "made"}
	em.mu.Unlock()
	if _, made := f.do("GET", base+"/made", ""); made["id"] != "shop-one:made" || made["access"] == nil {
		t.Errorf("unrecorded dataset: %v", made)
	}

	if _, list := f.do("GET", base, ""); list["kind"] != "bigquery#datasetList" || len(list["datasets"].([]any)) != 2 {
		t.Errorf("list: %v", list)
	} else {
		for _, it := range list["datasets"].([]any) {
			if id := it.(map[string]any)["id"].(string); !strings.HasPrefix(id, "shop-one:") {
				t.Errorf("listed id %q", id)
			}
		}
	}

	// A delete answers 204, and what local-stack kept goes with the dataset.
	if code, _ := f.do("DELETE", base+"/d", ""); code != http.StatusNoContent {
		t.Errorf("delete: %d", code)
	}
	db, _ := f.svc.projectDB("shop-one")
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM bigquery_datasets WHERE dataset = 'd'`).Scan(&n)
	if n != 0 {
		t.Errorf("%d dataset rows left after delete", n)
	}
	if code, _ := f.do("GET", base+"/d", ""); code != http.StatusNotFound {
		t.Errorf("get after delete: %d", code)
	}
}

func TestTables(t *testing.T) {
	f := newFixture(t)
	ds := "/bigquery/v2/projects/shop-one/datasets/d"
	f.do("POST", "/bigquery/v2/projects/shop-one/datasets", `{"datasetReference":{"datasetId":"d"}}`)
	if code, _ := f.do("POST", ds+"/tables", `{"tableReference":{"tableId":"t"},"timePartitioning":{"type":"DAY","expirationMs":86400000}}`); code != http.StatusOK {
		t.Fatalf("insert table: %d", code)
	}
	em := f.emulator("shop-one")
	if sent := em.got[len(em.got)-1]; !strings.Contains(sent, `"expirationMs":"86400000"`) {
		t.Errorf("the emulator was sent %s", sent)
	}

	// Rows are matched to columns whatever their keys' case, as BigQuery does.
	f.do("POST", ds+"/tables", `{"tableReference":{"tableId":"people"},"schema":{"fields":[{"name":"name"}]}}`)
	f.do("POST", ds+"/tables/people/insertAll", `{"rows":[{"json":{"Name":"ana"}}]}`)
	if sent := em.got[len(em.got)-1]; !strings.HasSuffix(sent, `{"rows":[{"json":{"name":"ana"}}]}`) {
		t.Errorf("insertAll reached the emulator as %s", sent)
	}

	// Policies are local-stack's, on tables that exist.
	policy := `{"policy":{"bindings":[{"role":"roles/bigquery.dataViewer","members":["user:ana@example.com"]}]}}`
	if code, out := f.do("POST", ds+"/tables/t:setIamPolicy", policy); code != http.StatusOK || out["etag"] == nil {
		t.Fatalf("setIamPolicy: %d %v", code, out)
	}
	if _, out := f.do("POST", ds+"/tables/t:getIamPolicy", `{}`); !strings.Contains(toJSON(out), "ana@example.com") {
		t.Errorf("getIamPolicy: %v", out)
	}
	if _, out := f.do("POST", ds+"/tables/t:testIamPermissions", `{"permissions":["bigquery.tables.get"]}`); toJSON(out["permissions"]) != `["bigquery.tables.get"]` {
		t.Errorf("testIamPermissions: %v", out)
	}
	if code, _ := f.do("POST", ds+"/tables/nope:getIamPolicy", `{}`); code != http.StatusNotFound {
		t.Errorf("getIamPolicy on a missing table: %d", code)
	}

	// A table made again under the same name starts with no policy, whether
	// it went on its own or with its dataset.
	for _, del := range []string{ds + "/tables/t", ds + "?deleteContents=true"} {
		if code, _ := f.do("DELETE", del, ""); code != http.StatusNoContent {
			t.Fatalf("DELETE %s: %d", del, code)
		}
		f.do("POST", "/bigquery/v2/projects/shop-one/datasets", `{"datasetReference":{"datasetId":"d"}}`)
		f.do("POST", ds+"/tables", `{"tableReference":{"tableId":"t"}}`)
		if _, out := f.do("POST", ds+"/tables/t:getIamPolicy", `{}`); out["bindings"] != nil {
			t.Errorf("after DELETE %s, the old policy is back: %v", del, out)
		}
		f.do("POST", ds+"/tables/t:setIamPolicy", policy)
	}
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestEmulatorPerProject(t *testing.T) {
	f := newFixture(t)
	f.do("GET", "/bigquery/v2/projects/shop-one/datasets", "")
	f.do("GET", "/bigquery/v2/projects/shop-two/datasets", "")
	f.do("GET", "/bigquery/v2/projects/shop-one/datasets", "")
	f.rt.Mu.Lock()
	started := append([]containers.Container(nil), f.rt.Started...)
	f.rt.Mu.Unlock()
	if len(started) != 2 {
		t.Fatalf("%d containers started, want one per project", len(started))
	}
	for i, p := range []string{"shop-one", "shop-two"} {
		c := started[i]
		dir := filepath.Join(localstack.ProjectDir(f.dir, p), "bigquery")
		if c.Name != f.svc.containerName(p) || c.Mounts[dir] != dataMount || c.Env["STORAGE_EMULATOR_HOST"] == "" ||
			!strings.Contains(strings.Join(c.Args, " "), "--project="+p+" ") || c.Labels[containers.LabelKind] != KindBigQuery {
			t.Errorf("container %d: %+v", i, c)
		}
	}
}

func TestStartFailureIsRetried(t *testing.T) {
	f := newFixture(t)
	f.rt.StartErr = func(containers.Container) error { return errors.New("Cannot connect to the Docker daemon") }
	code, out := f.do("GET", "/bigquery/v2/projects/shop-one/datasets", "")
	if msg := toJSON(out); code != http.StatusServiceUnavailable || !strings.Contains(msg, "BigQuery isn't running for shop-one") || !strings.Contains(msg, "Docker daemon") {
		t.Errorf("with Docker down: %d %s", code, msg)
	}
	f.rt.Mu.Lock()
	f.rt.StartErr = nil
	f.rt.Mu.Unlock()
	if code, _ := f.do("GET", "/bigquery/v2/projects/shop-one/datasets", ""); code != http.StatusOK {
		t.Errorf("with Docker back: %d", code)
	}
}

func TestWritesOneAtATime(t *testing.T) {
	f := newFixture(t)
	f.do("POST", "/bigquery/v2/projects/shop-one/datasets", `{"datasetReference":{"datasetId":"d"}}`)
	em := f.emulator("shop-one")
	em.mu.Lock()
	em.maxInFlight = 0
	em.turn, em.arrived = make(chan struct{}), make(chan struct{}, 10)
	em.mu.Unlock()
	const n = 5
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.do("POST", "/bigquery/v2/projects/shop-one/datasets/d/tables", `{"tableReference":{"tableId":"t`+string(rune('a'+i))+`"}}`)
		}()
	}
	// Each write is held in the emulator until the rest have either queued
	// in the proxy (they wait their turn) or reached the emulator too (they
	// didn't). One of the two always happens, so no clock is needed.
	inFlight := func() int { em.mu.Lock(); defer em.mu.Unlock(); return em.inFlight }
	for i := range n {
		<-em.arrived
		for queuedWrites() < n-1-i && inFlight() == 1 {
			runtime.Gosched()
		}
		if inFlight() > 1 {
			t.Errorf("%d writes reached the emulator at once", inFlight())
			close(em.turn) // let them all finish
			break
		}
		em.turn <- struct{}{}
	}
	wg.Wait()
}

// queuedWrites counts the requests waiting in the proxy for their turn to
// write, from the goroutines' stacks.
func queuedWrites() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "(*RWMutex).Lock") && strings.Contains(g, "bigquery.(*Service).ServeHTTP") {
			n++
		}
	}
	return n
}

func TestPathsAndUploads(t *testing.T) {
	f := newFixture(t)
	// The Node.js client sends paths without /bigquery/v2.
	if code, out := f.do("GET", "/projects/shop-one/datasets", ""); code != http.StatusOK || out["kind"] != "bigquery#datasetList" {
		t.Errorf("unprefixed: %d %v", code, out)
	}
	// A load from a local file is an upload, sent on as it is.
	req, _ := http.NewRequest("POST", f.srv.URL+"/upload/bigquery/v2/projects/shop-one/jobs?uploadType=multipart", strings.NewReader("--b\r\n..."))
	req.Header.Set("Content-Type", "multipart/related; boundary=b")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	em := f.emulator("shop-one")
	if last := em.got[len(em.got)-1]; last != "POST /upload/bigquery/v2/projects/shop-one/jobs --b\r\n..." || em.ctypes[len(em.ctypes)-1] != "multipart/related; boundary=b" {
		t.Errorf("upload reached the emulator as %q (%s)", last, em.ctypes[len(em.ctypes)-1])
	}
	// Self links name local-stack, not the container.
	if !strings.Contains(string(b), f.srv.URL+"/upload/bigquery/v2/projects/shop-one/jobs") {
		t.Errorf("upload answer: %s", b)
	}
	// A load job with no source format gets BigQuery's default.
	f.do("POST", "/bigquery/v2/projects/shop-one/jobs", `{"configuration":{"load":{"sourceUris":["gs://b/o.csv"]}}}`)
	if last := em.got[len(em.got)-1]; !strings.Contains(last, `"sourceFormat":"CSV"`) {
		t.Errorf("load job reached the emulator as %s", last)
	}
	// What the emulator lacks answers as every API local-stack doesn't emulate.
	if code, out := f.do("GET", "/bigquery/v2/projects/shop-one/datasets/d/routines", ""); code != http.StatusNotImplemented || !strings.Contains(toJSON(out), "local-stack doesn't emulate GET") {
		t.Errorf("routines: %d %v", code, out)
	}
	if code, _ := f.do("GET", "/other", ""); code != http.StatusNotFound {
		t.Errorf("outside /projects: %d", code)
	}
	if code, _ := f.do("GET", "/projects/Not_A_Project/datasets", ""); code != http.StatusBadRequest {
		t.Errorf("invalid project: %d", code)
	}
}

func TestProjectsAndServiceAccount(t *testing.T) {
	f := newFixture(t)
	f.do("POST", "/bigquery/v2/projects/shop-one/datasets", `{"datasetReference":{"datasetId":"d"}}`)
	if _, out := f.do("GET", "/bigquery/v2/projects", ""); toJSON(out["projects"]) == "[]" || !strings.Contains(toJSON(out), `"id":"shop-one"`) {
		t.Errorf("projects: %v", out)
	}
	_, out := f.do("GET", "/bigquery/v2/projects/shop-one/serviceAccount", "")
	if want := "bq-" + localstack.ProjectNumber("shop-one") + "@bigquery-encryption.iam.gserviceaccount.com"; out["email"] != want {
		t.Errorf("service account: %v, want %s", out["email"], want)
	}
	f.rt.Mu.Lock()
	n := len(f.rt.Started)
	f.rt.Mu.Unlock()
	if n != 1 {
		t.Errorf("%d containers started: listing projects and the service account need none", n)
	}
}

// fakeStorage is local-stack's Cloud Storage, for load and extract jobs.
func fakeStorage(t *testing.T, objects map[string]string) (*httptest.Server, *[]string) {
	var got []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.EscapedPath())
		mu.Unlock()
		// As local-stack's: the object is one escaped path segment.
		const prefix = "/storage/v1/b/real-bucket/o/"
		seg, isObject := strings.CutPrefix(r.URL.EscapedPath(), prefix)
		if name, err := url.PathUnescape(seg); err == nil && isObject && !strings.Contains(seg, "/") {
			if body, ok := objects[name]; ok {
				w.Header().Set("X-Goog-Hash", "crc32c=AAAAAA==") // of the stored file, not the one served
				w.Write([]byte(body))
				return
			}
		}
		w.Write([]byte(`{"bucket":"real-bucket"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func TestLoadJobs(t *testing.T) {
	f := newFixture(t)
	storage, calls := fakeStorage(t, map[string]string{"in/orders.csv": "1,a\n2,b\n", "head.csv": "id,c\n3,c\n", "rows.json": `{"id":1}`})
	f.svc.SetStorageURL(storage.URL)
	ds := "/bigquery/v2/projects/shop-one/datasets/d"
	f.do("POST", "/bigquery/v2/projects/shop-one/datasets", `{"datasetReference":{"datasetId":"d"}}`)
	f.do("POST", ds+"/tables", `{"tableReference":{"tableId":"t"},"schema":{"fields":[{"name":"id"},{"name":"c"}]}}`)
	em := f.emulator("shop-one")
	dest := `"destinationTable":{"projectId":"shop-one","datasetId":"d","tableId":"t"}`
	loaded := func(code int, out map[string]any) string {
		t.Helper()
		if code != http.StatusOK {
			t.Fatalf("load job: %d %v", code, out)
		}
		em.mu.Lock()
		defer em.mu.Unlock()
		if len(em.loaded) != 1 {
			t.Fatalf("the emulator read %v", em.loaded)
		}
		for u, body := range em.loaded {
			delete(em.loaded, u)
			if !strings.HasPrefix(u, "gs://"+loadPrefix) {
				t.Errorf("the emulator read %s, not a one-off bucket", u)
			}
			return body
		}
		return ""
	}

	// Without skipLeadingRows, every row loads: the emulator gets the
	// table's columns for the header its loader takes.
	code, out := f.do("POST", "/bigquery/v2/projects/shop-one/jobs", `{"configuration":{"load":{"sourceUris":["gs://real-bucket/in/orders.csv"],`+dest+`}}}`)
	if got := loaded(code, out); got != "id,c\n1,a\n2,b\n" {
		t.Errorf("CSV as the emulator read it: %q", got)
	}
	// The answer names the job's own sources and has BigQuery's times.
	if toJSON(out["configuration"].(map[string]any)["load"].(map[string]any)["sourceUris"]) != `["gs://real-bucket/in/orders.csv"]` {
		t.Errorf("sourceUris answered: %v", out["configuration"])
	}
	if out["statistics"].(map[string]any)["creationTime"] != "1796397616000" {
		t.Errorf("creationTime: %v", out["statistics"])
	}
	// The stored file's hash isn't the served file's, so the emulator's
	// client (which checks it) mustn't get it.
	if h := em.hashes[len(em.hashes)-1]; h != "" {
		t.Errorf("the emulator got X-Goog-Hash %q", h)
	}

	// A file with its own header row skips it once.
	code, out = f.do("POST", "/bigquery/v2/projects/shop-one/jobs", `{"configuration":{"load":{"skipLeadingRows":1,"sourceUris":["gs://real-bucket/head.csv"],`+dest+`}}}`)
	if got := loaded(code, out); got != "id,c\n3,c\n" {
		t.Errorf("CSV with a header, as the emulator read it: %q", got)
	}
	// JSON files pass unchanged.
	code, out = f.do("POST", "/bigquery/v2/projects/shop-one/jobs", `{"configuration":{"load":{"sourceFormat":"NEWLINE_DELIMITED_JSON","sourceUris":["gs://real-bucket/rows.json"],`+dest+`}}}`)
	if got := loaded(code, out); got != `{"id":1}` {
		t.Errorf("JSON as the emulator read it: %q", got)
	}
	// Once its load is answered, a one-off bucket is gone.
	if code, _ := f.do("GET", "/storage/v1/b/"+loadPrefix+"0123/o/x?alt=media", ""); code != http.StatusNotFound {
		t.Errorf("a finished load's bucket: %d", code)
	}
	// A job read later names its own sources too, recorded by id.
	jobID := out["jobReference"].(map[string]any)["jobId"].(string)
	if _, job := f.do("GET", "/bigquery/v2/projects/shop-one/jobs/"+jobID, ""); toJSON(job["configuration"]) != `{"load":{"sourceUris":["gs://real-bucket/rows.json"]}}` {
		t.Errorf("jobs.get: %v", job)
	}

	// Any other Cloud Storage call (an extract's write) passes through as it is.
	req, _ := http.NewRequest("POST", f.srv.URL+"/upload/storage/v1/b/real-bucket/o?uploadType=media&name=out%2Fpart.csv", strings.NewReader("x"))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if last := (*calls)[len(*calls)-1]; last != "POST /upload/storage/v1/b/real-bucket/o" {
		t.Errorf("extract write reached Cloud Storage as %q", last)
	}
}

func TestUploadLoad(t *testing.T) {
	f := newFixture(t)
	f.do("POST", "/bigquery/v2/projects/shop-one/datasets", `{"datasetReference":{"datasetId":"d"}}`)
	f.do("POST", "/bigquery/v2/projects/shop-one/datasets/d/tables", `{"tableReference":{"tableId":"t"},"schema":{"fields":[{"name":"id"},{"name":"c"}]}}`)
	body := "--b\r\nContent-Type: application/json\r\n\r\n" +
		`{"configuration":{"load":{"destinationTable":{"projectId":"shop-one","datasetId":"d","tableId":"t"}}}}` +
		"\r\n--b\r\nContent-Type: application/octet-stream\r\n\r\n1,a\n\r\n--b--\r\n"
	req, _ := http.NewRequest("POST", f.srv.URL+"/upload/bigquery/v2/projects/shop-one/jobs?uploadType=multipart", strings.NewReader(body))
	req.Header.Set("Content-Type", "multipart/related; boundary=b")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	em := f.emulator("shop-one")
	sent := em.got[len(em.got)-2] // then the job is read back
	for _, want := range []string{`"sourceFormat":"CSV"`, `"jobId":"job_`, "\r\n\r\nid,c\n1,a\n\r\n--b--"} {
		if !strings.Contains(sent, want) {
			t.Errorf("upload reached the emulator without %q:\n%s", want, sent)
		}
	}
}

func TestResumableUpload(t *testing.T) {
	f := newFixture(t)
	f.do("POST", "/bigquery/v2/projects/shop-one/datasets", `{"datasetReference":{"datasetId":"d"}}`)
	f.do("POST", "/bigquery/v2/projects/shop-one/datasets/d/tables", `{"tableReference":{"tableId":"t"},"schema":{"fields":[{"name":"id"},{"name":"c"}]}}`)
	res, err := http.Post(f.srv.URL+"/upload/bigquery/v2/projects/shop-one/jobs?uploadType=resumable", "application/json",
		strings.NewReader(`{"configuration":{"load":{"destinationTable":{"projectId":"shop-one","datasetId":"d","tableId":"t"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	session := res.Header.Get("Location")
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(session, f.srv.URL+"/upload/bigquery/v2/projects/shop-one/jobs?uploadType=resumable&upload_id=") {
		t.Fatalf("start: %d, Location %q", res.StatusCode, session)
	}
	put := func(body, contentRange string) *http.Response {
		req, _ := http.NewRequest("PUT", session, strings.NewReader(body))
		req.Header.Set("Content-Range", contentRange)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	// Chunks of unknown total, then the last one, as Python sends them.
	if r := put("1,a\n", "bytes 0-3/*"); r.StatusCode != http.StatusPermanentRedirect || r.Header.Get("Range") != "bytes=0-3" {
		t.Errorf("first chunk: %d, Range %q", r.StatusCode, r.Header.Get("Range"))
	}
	// A chunk sent again (a retry) isn't added twice.
	put("1,a\n", "bytes 0-3/*")
	last := put("2,b\n", "bytes 4-7/8")
	if last.StatusCode != http.StatusOK {
		t.Errorf("last chunk: %d", last.StatusCode)
	}
	em := f.emulator("shop-one")
	// The answer is the job as read back (the emulator's upload answer has no status).
	if got := em.got[len(em.got)-1]; !strings.HasPrefix(got, "GET /bigquery/v2/projects/shop-one/jobs/job_") {
		t.Errorf("after the upload, the emulator was sent %s", got)

	}
	if sent := em.got[len(em.got)-2]; !strings.HasPrefix(sent, "POST /upload/bigquery/v2/projects/shop-one/jobs ") || !strings.Contains(sent, "\r\n\r\nid,c\n1,a\n2,b\n\r\n") || !strings.Contains(sent, `"sourceFormat":"CSV"`) {
		t.Errorf("the emulator was sent %s", sent)
	}
	// The session is done.
	if r := put("x", "bytes 8-8/9"); r.StatusCode != http.StatusNotFound {
		t.Errorf("after the end: %d", r.StatusCode)
	}
}

func TestAppendRows(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	ds := "projects/shop-one/datasets/logs"
	times := []string{"timestamp"}
	if _, err := f.svc.AppendRows(ctx, ds, "stderr", true, times, []map[string]any{{"textPayload": "a"}}); err == nil {
		t.Error("rows went to a dataset that doesn't exist")
	}
	f.do("POST", "/bigquery/v2/projects/shop-one/datasets", `{"datasetReference":{"projectId":"shop-one","datasetId":"logs"}}`)

	// The first rows make the table, partitioned on the time column.
	if _, err := f.svc.AppendRows(ctx, ds, "stderr", true, times, []map[string]any{{"timestamp": "2026-12-04T09:00:00Z", "textPayload": "a", "labels": map[string]any{}}}); err != nil {
		t.Fatal(err)
	}
	em := f.emulator("shop-one")
	tbl := func() string { b, _ := json.Marshal(em.tables["logs/stderr"]); return string(b) }
	if got := tbl(); !strings.Contains(got, `"timePartitioning":{"field":"timestamp","type":"DAY"}`) ||
		!strings.Contains(got, `{"name":"textPayload","type":"STRING"},{"name":"timestamp","type":"TIMESTAMP"}`) {
		t.Errorf("table: %s", got)
	}

	// A row with new fields makes the table again, wider, with its rows;
	// one whose field changed type is left out.
	skipped, err := f.svc.AppendRows(ctx, ds, "stderr", true, times, []map[string]any{
		{"timestamp": "2026-12-04T09:01:00Z", "jsonPayload": map[string]any{"message": "b", "n": 2.0, "tags": []any{"x", "y"}}},
		{"timestamp": "2026-12-04T09:02:00Z", "textPayload": 7.0},
	})
	if err != nil || skipped != 1 {
		t.Fatalf("append: %d skipped, %v", skipped, err)
	}
	if got := tbl(); !strings.Contains(got, `{"fields":[{"name":"message","type":"STRING"},{"name":"n","type":"FLOAT"},{"mode":"REPEATED","name":"tags","type":"STRING"}],"name":"jsonPayload","type":"RECORD"}`) ||
		!strings.Contains(got, `"timePartitioning"`) {
		t.Errorf("widened table: %s", got)
	}
	if got, _ := json.Marshal(em.rows["logs/stderr"]); string(got) != `[{"textPayload":"a","timestamp":"2026-12-04T09:00:00Z"},{"jsonPayload":{"message":"b","n":2,"tags":["x","y"]},"timestamp":"2026-12-04T09:01:00Z"}]` {
		t.Errorf("rows: %s", got)
	}

	// Rows that fit go in without making the table again.
	before := len(em.got)
	if _, err := f.svc.AppendRows(ctx, ds, "stderr", true, times, []map[string]any{{"timestamp": "2026-12-04T09:03:00Z", "jsonPayload": map[string]any{"Message": "c"}}}); err != nil {
		t.Fatal(err)
	}
	for _, sent := range em.got[before:] {
		if strings.HasPrefix(sent, "DELETE") || strings.HasPrefix(sent, "POST /bigquery/v2/projects/shop-one/datasets/logs/tables ") {
			t.Errorf("made again for a row that fits: %s", sent)
		}
	}
	if n := len(em.rows["logs/stderr"]); n != 3 {
		t.Errorf("%d rows, want 3", n)
	}
}
