package bigquery

// The rules behind the proxy, as pure functions: what a request is about,
// and how request and response bodies are mended on the way through.

import (
	"bytes"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
)

// Route kinds: what a request is about.
const (
	kindProjects       = "projects"       // GET /projects
	kindServiceAccount = "serviceAccount" // GET /projects/P/serviceAccount
	kindDatasets       = "datasets"       // /projects/P/datasets
	kindDataset        = "dataset"        // /projects/P/datasets/D
	kindTables         = "tables"         // /projects/P/datasets/D/tables
	kindTable          = "table"          // /projects/P/datasets/D/tables/T
	kindIAM            = "iam"            // .../tables/T:getIamPolicy and the like
	kindOther          = "other"          // the rest: data, jobs, queries, routines
)

// route is what a request is about. Its path has no /bigquery/v2 prefix.
type route struct {
	kind                    string
	project, dataset, table string
	// For kindIAM: the resource ("projects/P/datasets/D/tables/T") and the
	// method ("getIamPolicy", "setIamPolicy" or "testIamPermissions").
	resource, verb string
}

var iamVerbs = map[string]bool{"getIamPolicy": true, "setIamPolicy": true, "testIamPermissions": true}

// parseRoute reads a request path. ok is false for a path outside
// /projects.
func parseRoute(path string) (r route, ok bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if parts[0] != "projects" {
		return route{}, false
	}
	if len(parts) == 1 {
		return route{kind: kindProjects}, true
	}
	r.project = parts[1]
	rest := parts[2:]
	// A trailing ":verb" on the last segment is an IAM method on a table or
	// routine.
	if n := len(rest); n == 4 && (rest[2] == "tables" || rest[2] == "routines") {
		if name, verb, found := strings.Cut(rest[3], ":"); found && iamVerbs[verb] {
			r.dataset, r.table = rest[1], name
			r.kind, r.verb = kindIAM, verb
			r.resource = strings.Join([]string{"projects", r.project, "datasets", r.dataset, rest[2], name}, "/")
			return r, true
		}
	}
	switch {
	case len(rest) == 1 && rest[0] == "serviceAccount":
		r.kind = kindServiceAccount
	case len(rest) == 1 && rest[0] == "datasets":
		r.kind = kindDatasets
	case len(rest) == 2 && rest[0] == "datasets":
		r.kind, r.dataset = kindDataset, rest[1]
	case len(rest) == 3 && rest[0] == "datasets" && rest[2] == "tables":
		r.kind, r.dataset = kindTables, rest[1]
	case len(rest) == 4 && rest[0] == "datasets" && rest[2] == "tables":
		r.kind, r.dataset, r.table = kindTable, rest[1], rest[3]
	default:
		r.kind = kindOther
		if len(rest) >= 2 && rest[0] == "datasets" {
			r.dataset = rest[1]
		}
		if len(rest) >= 4 && rest[0] == "datasets" && rest[2] == "tables" {
			r.table = rest[3]
		}
	}
	return r, true
}

// notInt64 are the numeric fields of datasets and tables that aren't int64:
// they stay numbers. Every other number in a dataset or table is an int64,
// which the API takes as a number or a string and the emulator only as a
// string (Terraform sends numbers). From BigQuery's discovery document.
var notInt64 = map[string]bool{
	"maxBadRecords": true, // int32
	"index":         true, // int32, a model's training iterations
	"evalLoss":      true, "learnRate": true, "trainingLoss": true,
	"deltaBudget": true, "deltaBudgetRemaining": true, "deltaPerQuery": true,
	"epsilonBudget": true, "epsilonBudgetRemaining": true, "maxEpsilonPerQuery": true,
}

// int64Strings rewrites a dataset or table body so its int64 fields are
// strings. A body that isn't a JSON object comes back as it is, for the
// emulator to reject.
func int64Strings(body []byte) []byte {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var v map[string]any
	if err := d.Decode(&v); err != nil {
		return body
	}
	out, err := json.Marshal(stringify(v, ""))
	if err != nil {
		return body
	}
	return out
}

func stringify(v any, key string) any {
	switch x := v.(type) {
	case json.Number:
		if notInt64[key] {
			return x
		}
		return x.String()
	case map[string]any:
		for k, e := range x {
			x[k] = stringify(e, k)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = stringify(e, key)
		}
		return x
	}
	return v
}

// defaultAccess is a new dataset's access list when its request has none:
// what BigQuery gives one, less the creator's own entry (local-stack has no
// signed-in user).
func defaultAccess() json.RawMessage {
	return json.RawMessage(`[{"role":"WRITER","specialGroup":"projectWriters"},{"role":"OWNER","specialGroup":"projectOwners"},{"role":"READER","specialGroup":"projectReaders"}]`)
}

// datasetMeta is what local-stack keeps of a dataset beside the emulator,
// which drops it: its access list (dataset IAM is built on it) and its
// times.
type datasetMeta struct {
	Access            json.RawMessage
	Created, Modified int64 // ms since the epoch
}

// fillDataset adds to a dataset from the emulator what BigQuery returns
// and the emulator doesn't: its full id, kind, self link, access list,
// times and etag. base is local-stack's BigQuery URL.
func fillDataset(ds map[string]any, project, dataset string, meta datasetMeta, base string) {
	ds["kind"] = "bigquery#dataset"
	ds["id"] = project + ":" + dataset
	ds["selfLink"] = base + "/bigquery/v2/projects/" + project + "/datasets/" + dataset
	ds["access"] = meta.Access
	ds["creationTime"] = strconv.FormatInt(meta.Created, 10)
	ds["lastModifiedTime"] = strconv.FormatInt(meta.Modified, 10)
	if loc, _ := ds["location"].(string); loc == "" {
		ds["location"] = "US" // BigQuery's default
	}
	setEtag(ds)
}

// fillListedDataset adds a listed dataset's full id and kind.
func fillListedDataset(ds map[string]any, project string) {
	ref, _ := ds["datasetReference"].(map[string]any)
	id, _ := ref["datasetId"].(string)
	ds["kind"] = "bigquery#dataset"
	ds["id"] = project + ":" + id
	if loc, _ := ds["location"].(string); loc == "" {
		ds["location"] = "US"
	}
}

// setEtag sets a resource's etag from its other fields, so it changes
// whenever they do.
func setEtag(res map[string]any) {
	delete(res, "etag")
	b, _ := json.Marshal(res)
	sum := md5.Sum(b)
	res["etag"] = base64.StdEncoding.EncodeToString(sum[:])
}

// jobDefaults gives a job what BigQuery assumes and the emulator doesn't:
// a job id when the request has none (the emulator fails without one), and
// for a load job the CSV source format. A body that isn't JSON comes back
// as it is.
func jobDefaults(body []byte, newID func() string) []byte {
	var job map[string]any
	if json.Unmarshal(body, &job) != nil {
		return body
	}
	ref, _ := job["jobReference"].(map[string]any)
	if ref == nil {
		ref = map[string]any{}
		job["jobReference"] = ref
	}
	if id, _ := ref["jobId"].(string); id == "" {
		ref["jobId"] = newID()
	}
	conf, _ := job["configuration"].(map[string]any)
	if load, _ := conf["load"].(map[string]any); load != nil {
		if f, _ := load["sourceFormat"].(string); f == "" {
			load["sourceFormat"] = "CSV"
		}
	}
	out, err := json.Marshal(job)
	if err != nil {
		return body
	}
	return out
}

// paramStrings turns query parameter values sent as JSON numbers or
// booleans (the Node.js client sends them so) into the strings the
// emulator takes; BigQuery takes either. A body without parameters, or
// that isn't JSON, comes back as it is.
func paramStrings(body []byte) []byte {
	if !bytes.Contains(body, []byte(`"queryParameters"`)) {
		return body
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var v map[string]any
	if d.Decode(&v) != nil {
		return body
	}
	walkParams(v, false)
	out, err := json.Marshal(v)
	if err != nil {
		return body
	}
	return out
}

// walkParams stringifies every "value" inside a queryParameters list:
// parameterValue.value, its arrayValues and its structValues.
func walkParams(v any, inParams bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if inParams && k == "value" {
				switch val := e.(type) {
				case json.Number:
					x[k] = val.String()
				case bool:
					x[k] = strconv.FormatBool(val)
				}
				continue
			}
			walkParams(e, inParams || k == "queryParameters")
		}
	case []any:
		for _, e := range x {
			walkParams(e, inParams)
		}
	}
}

// csvForEmulator rewrites a CSV file for the emulator's loader, which
// always takes the first line for a header: matched to the columns by name,
// or else ignored. It drops the skip lines the job asked to skip (the
// emulator ignores skipLeadingRows) and puts the table's column names
// first, so every row loads, in column order, as in BigQuery.
func csvForEmulator(data []byte, skip int, columns []string, delimiter string) []byte {
	for ; skip > 0 && len(data) > 0; skip-- {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			data = nil
			break
		}
		data = data[i+1:]
	}
	if delimiter == "" {
		delimiter = ","
	}
	return append([]byte(strings.Join(columns, delimiter)+"\n"), data...)
}

// msTimes turns times the emulator gives in seconds into the milliseconds
// BigQuery gives. A value already in milliseconds (any time after 1973) is
// left alone.
func msTimes(m map[string]any, keys ...string) {
	for _, k := range keys {
		s, _ := m[k].(string)
		n, err := strconv.ParseInt(s, 10, 64)
		if err == nil && n > 0 && n < 100_000_000_000 {
			m[k] = strconv.FormatInt(n*1000, 10)
		}
	}
}

// field is a column of a table's schema.
type field struct {
	Name   string  `json:"name"`
	Fields []field `json:"fields"` // a RECORD's
}

// rowsInSchemaCase renames the keys of an insertAll request's rows to the
// case of the table's columns. BigQuery matches column names whatever
// their case (the Go client sends its struct's field names); the emulator
// only in the same case. Keys no column has, and bodies that aren't JSON,
// are left for the emulator to reject.
func rowsInSchemaCase(body []byte, schema []field) []byte {
	var req map[string]any
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber() // row values pass through as they were sent
	if d.Decode(&req) != nil {
		return body
	}
	rows, _ := req["rows"].([]any)
	for _, r := range rows {
		if row, ok := r.(map[string]any); ok {
			if vals, ok := row["json"].(map[string]any); ok {
				row["json"] = inSchemaCase(vals, schema)
			}
		}
	}
	out, err := json.Marshal(req)
	if err != nil {
		return body
	}
	return out
}

func inSchemaCase(vals map[string]any, schema []field) map[string]any {
	out := make(map[string]any, len(vals))
	for k, v := range vals {
		f := lookupField(schema, k)
		if f == nil {
			out[k] = v
			continue
		}
		if len(f.Fields) > 0 {
			v = recordInSchemaCase(v, f.Fields)
		}
		out[f.Name] = v
	}
	return out
}

// recordInSchemaCase renames a RECORD value's keys: one record, or a
// repeated field's list of them.
func recordInSchemaCase(v any, fields []field) any {
	switch x := v.(type) {
	case map[string]any:
		return inSchemaCase(x, fields)
	case []any:
		for i, e := range x {
			x[i] = recordInSchemaCase(e, fields)
		}
		return x
	}
	return v
}

func lookupField(schema []field, name string) *field {
	for i := range schema {
		if schema[i].Name == name {
			return &schema[i]
		}
	}
	for i := range schema {
		if strings.EqualFold(schema[i].Name, name) {
			return &schema[i]
		}
	}
	return nil
}

// emulatorBase is the address the emulator puts in self links.
const emulatorBase = "http://0.0.0.0:" + restPort

// rewriteLinks points the emulator's self links at local-stack.
func rewriteLinks(body []byte, base string) []byte {
	return bytes.ReplaceAll(body, []byte(emulatorBase), []byte(base))
}
