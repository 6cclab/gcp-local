package bigquery

// Load jobs. The emulator reads a load's files from Cloud Storage, and its
// CSV loader always takes a file's first line for a header (and ignores
// skipLeadingRows), so a file without one would lose its first row. So the
// emulators reach Cloud Storage through local-stack's BigQuery port: a load
// job's sources are renamed to a one-off bucket ("ls-load-..."), and when the
// emulator reads one, local-stack reads the real object and gives the
// emulator the file as its loader needs it (csvForEmulator). Every other
// Cloud Storage call (an extract job's writes) passes through as it is.

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
)

// loadPrefix starts the one-off bucket names of a load job's sources.
const loadPrefix = "ls-load-"

// loadSource is what a one-off bucket stands for.
type loadSource struct {
	bucket string
	// columns, for a CSV load into a table whose columns are known, are
	// put first in each file; nil passes files unchanged.
	columns   []string
	skip      int
	delimiter string
}

func newJobID() string {
	b := make([]byte, 15)
	rand.Read(b)
	return "job_" + base64.RawURLEncoding.EncodeToString(b)
}

func newLoadBucket() string {
	b := make([]byte, 8)
	rand.Read(b)
	return loadPrefix + hex.EncodeToString(b)
}

// SetStorageURL tells the service where local-stack's Cloud Storage
// listens, for the emulators' load and extract jobs.
func (s *Service) SetStorageURL(u string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storageURL = strings.TrimSuffix(u, "/")
}

func (s *Service) storage() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.storageURL
}

func (s *Service) loadSourceFor(bucket string) (loadSource, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src, ok := s.loads[bucket]
	return src, ok
}

// insertJob starts a job, with BigQuery's defaults, and for a load job,
// with its sources read through local-stack.
func (h *handler) insertJob() (*reply, error) {
	h.body = jobDefaults(h.body, newJobID)
	var job map[string]any
	if json.Unmarshal(h.body, &job) != nil {
		return h.pass()
	}
	conf, _ := job["configuration"].(map[string]any)
	load, _ := conf["load"].(map[string]any)
	var buckets []string
	var original any
	if load != nil {
		original = load["sourceUris"]
		src := h.csvSource(load)
		uris, _ := load["sourceUris"].([]any)
		renamed := make([]any, len(uris))
		for i, u := range uris {
			renamed[i] = u
			bucket, object, ok := strings.Cut(strings.TrimPrefix(toString(u), "gs://"), "/")
			if !ok || !strings.HasPrefix(toString(u), "gs://") {
				continue
			}
			one := newLoadBucket()
			src.bucket = bucket
			h.s.mu.Lock()
			h.s.loads[one] = src
			h.s.mu.Unlock()
			buckets = append(buckets, one)
			renamed[i] = "gs://" + one + "/" + object
		}
		load["sourceUris"] = renamed
		if src.columns != nil {
			delete(load, "skipLeadingRows") // done by csvForEmulator
		}
		h.body, _ = json.Marshal(job)
	}
	res, err := h.pass()
	// The emulator runs a load before it answers, so the names are done with.
	h.s.mu.Lock()
	for _, b := range buckets {
		delete(h.s.loads, b)
	}
	h.s.mu.Unlock()
	if err != nil || res.status != http.StatusOK {
		return res, err
	}
	if len(buckets) > 0 {
		ref, _ := job["jobReference"].(map[string]any)
		uris, _ := json.Marshal(original)
		db, err := h.s.projectDB(h.rt.project)
		if err != nil {
			return nil, err
		}
		if _, err := db.Exec(`INSERT OR REPLACE INTO bigquery_loads (job_id, source_uris) VALUES (?, ?)`, toString(ref["jobId"]), string(uris)); err != nil {
			return nil, err
		}
	}
	return h.withJobs(res)
}

// csvSource is how a load's CSV files are rewritten for the emulator: with
// no columns (files pass unchanged) unless it is a CSV load, not
// autodetected, into a table whose columns are known.
func (h *handler) csvSource(load map[string]any) loadSource {
	var src loadSource
	if load["sourceFormat"] != "CSV" || load["autodetect"] == true {
		return src
	}
	src.columns = h.loadColumns(load)
	src.skip, _ = strconv.Atoi(strings.TrimSpace(toString(load["skipLeadingRows"])))
	src.delimiter = toString(load["fieldDelimiter"])
	if src.delimiter == "tab" || src.delimiter == `\t` {
		src.delimiter = "\t"
	}
	return src
}

// insertUpload starts a load job from a file in the request (a multipart
// upload), rewriting a CSV file as csvSource says.
func (h *handler) insertUpload() (*reply, error) {
	mediaType, params, err := mime.ParseMediaType(h.ctype)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") || params["boundary"] == "" {
		return h.pass()
	}
	type part struct {
		header textproto.MIMEHeader
		body   []byte
	}
	var parts []part
	mr := multipart.NewReader(bytes.NewReader(h.body), params["boundary"])
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return h.pass() // for the emulator to reject
		}
		b, _ := io.ReadAll(p)
		parts = append(parts, part{p.Header, b})
	}
	if len(parts) != 2 {
		return h.pass()
	}
	parts[0].body = jobDefaults(parts[0].body, newJobID)
	var job map[string]any
	if json.Unmarshal(parts[0].body, &job) == nil {
		conf, _ := job["configuration"].(map[string]any)
		if load, _ := conf["load"].(map[string]any); load != nil {
			if src := h.csvSource(load); src.columns != nil {
				parts[1].body = csvForEmulator(parts[1].body, src.skip, src.columns, src.delimiter)
				delete(load, "skipLeadingRows")
				parts[0].body, _ = json.Marshal(job)
			}
		}
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.SetBoundary(params["boundary"])
	for _, p := range parts {
		pw, err := mw.CreatePart(p.header)
		if err != nil {
			return nil, err
		}
		pw.Write(p.body)
	}
	mw.Close()
	h.body = buf.Bytes()
	res, err := h.pass()
	if err != nil || res.status != http.StatusOK {
		return res, err
	}
	// The emulator's answer to an upload has no status, which clients take
	// for a job not yet started (Python then starts it again); the job read
	// back has it.
	var started struct {
		JobReference struct{ JobID string } `json:"jobReference"`
	}
	if json.Unmarshal(res.body, &started) == nil && started.JobReference.JobID != "" {
		got, err := h.s.forward(h.r.Context(), h.em, http.MethodGet, "/bigquery/v2/projects/"+h.rt.project+"/jobs/"+started.JobReference.JobID, "", "", nil)
		if err == nil && got.status == http.StatusOK {
			res = got
		}
	}
	return h.withJobs(res)
}

// loadColumns are the column names a CSV load fills: the job's schema, or
// the destination table's. nil when neither has one.
func (h *handler) loadColumns(load map[string]any) []string {
	names := func(fields []any) []string {
		var out []string
		for _, f := range fields {
			if m, ok := f.(map[string]any); ok {
				out = append(out, toString(m["name"]))
			}
		}
		return out
	}
	if schema, ok := load["schema"].(map[string]any); ok {
		if fields, ok := schema["fields"].([]any); ok && len(fields) > 0 {
			return names(fields)
		}
	}
	dest, _ := load["destinationTable"].(map[string]any)
	project := toString(dest["projectId"])
	if project == "" {
		project = h.rt.project
	}
	if project != h.rt.project {
		return nil // another project's emulator: not this one's to read
	}
	t, err := h.s.forward(h.r.Context(), h.em, http.MethodGet, "/bigquery/v2/projects/"+project+"/datasets/"+toString(dest["datasetId"])+"/tables/"+toString(dest["tableId"]), "", "", nil)
	if err != nil || t.status != http.StatusOK {
		return nil
	}
	var tbl struct {
		Schema struct{ Fields []any } `json:"schema"`
	}
	json.Unmarshal(t.body, &tbl)
	return names(tbl.Schema.Fields)
}

// withJobs mends the emulator's jobs: times in milliseconds, and a load's
// own source URIs.
func (h *handler) withJobs(res *reply) (*reply, error) {
	var body map[string]any
	if json.Unmarshal(res.body, &body) != nil {
		return res, nil
	}
	jobs := []any{body}
	if list, ok := body["jobs"].([]any); ok {
		jobs = list
	}
	db, err := h.s.projectDB(h.rt.project)
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		job, _ := j.(map[string]any)
		if stats, ok := job["statistics"].(map[string]any); ok {
			msTimes(stats, "creationTime", "startTime", "endTime")
		}
		conf, _ := job["configuration"].(map[string]any)
		load, _ := conf["load"].(map[string]any)
		if load == nil {
			continue
		}
		ref, _ := job["jobReference"].(map[string]any)
		var uris string
		if db.QueryRow(`SELECT source_uris FROM bigquery_loads WHERE job_id = ?`, toString(ref["jobId"])).Scan(&uris) == nil {
			load["sourceUris"] = json.RawMessage(uris)
		}
	}
	res.body, _ = json.Marshal(body)
	return res, nil
}

// withTables gives the emulator's tables their times in milliseconds.
func withTables(res *reply) *reply {
	var body map[string]any
	if res.status != http.StatusOK || json.Unmarshal(res.body, &body) != nil {
		return res
	}
	tables := []any{body}
	if list, ok := body["tables"].([]any); ok {
		tables = list
	}
	for _, t := range tables {
		if m, ok := t.(map[string]any); ok {
			msTimes(m, "creationTime", "lastModifiedTime")
		}
	}
	res.body, _ = json.Marshal(body)
	return res
}

// serveStorage passes an emulator's Cloud Storage call to local-stack's,
// reading a load's one-off bucket from the real one.
func (s *Service) serveStorage(w http.ResponseWriter, r *http.Request) {
	base := s.storage()
	if base == "" {
		writeError(w, notFound("local-stack doesn't emulate %s %s.", r.Method, r.URL.Path))
		return
	}
	path := r.URL.EscapedPath() // object names can hold an escaped "/"
	var src loadSource
	var one string
	// The bucket is the first segment of an XML-style path, or follows /b/.
	parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 6)
	at := 0
	if (len(parts) > 3 && parts[0] == "storage" && parts[2] == "b") || (len(parts) > 4 && parts[0] == "upload" && parts[3] == "b") {
		at = 3
		if parts[0] == "upload" {
			at = 4
		}
	}
	if at < len(parts) && strings.HasPrefix(parts[at], loadPrefix) {
		var ok bool
		if src, ok = s.loadSourceFor(parts[at]); !ok {
			writeError(w, notFound("The load that read %s has finished.", parts[at]))
			return
		}
		one = parts[at]
		parts[at] = src.bucket
		path = "/" + strings.Join(parts, "/")
	}
	u := base + path
	if r.URL.RawQuery != "" {
		u += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u, r.Body)
	if err != nil {
		writeError(w, err)
		return
	}
	// A read of a file's content: an XML-style GET, or a JSON one with
	// alt=media (the emulator's).
	media := at == 0 || (at == 3 && len(parts) > 5 && parts[4] == "o" && r.URL.Query().Get("alt") == "media")
	mended := one != "" && media && r.Method == http.MethodGet && src.columns != nil
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Range", "X-Goog-Upload-Protocol"} {
		if v := r.Header.Get(k); v != "" && !(mended && k == "Range") {
			req.Header.Set(k, v)
		}
	}
	req.ContentLength = r.ContentLength
	res, err := s.client.Do(req)
	if err != nil {
		writeError(w, &apiError{http.StatusBadGateway, "backendError", "Cloud Storage didn't answer: " + err.Error()})
		return
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		writeError(w, &apiError{http.StatusBadGateway, "backendError", err.Error()})
		return
	}
	if one != "" {
		if mended && res.StatusCode == http.StatusOK {
			body = csvForEmulator(body, src.skip, src.columns, src.delimiter)
		}
		body = bytes.ReplaceAll(body, []byte(`"bucket":"`+src.bucket+`"`), []byte(`"bucket":"`+one+`"`))
	}
	for k, vs := range res.Header {
		switch k {
		case "Content-Length", "X-Goog-Hash", "Etag", "X-Goog-Stored-Content-Length":
			if one != "" {
				continue // the body may have changed
			}
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(res.StatusCode)
	w.Write(body)
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}
