package iamcheck

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// Hand-written REST APIs: Cloud DNS and BigQuery. Their routes aren't proto
// annotations, so each path maps to the permissions it needs here. The same
// catalog test (catalog_test.go) checks every permission these produce.

// routeCheck is one permission a request needs, on a resource.
type routeCheck struct {
	perm, resource string
	collections    []string
}

// WrapDNS guards Cloud DNS.
func (g *Guard) WrapDNS(next http.Handler) http.Handler {
	return g.wrap(next, g.checkPaths("dns", func(r *http.Request, _ []byte) ([]routeCheck, bool) { return dnsRoute(r) }), "")
}

// WrapBigQuery guards BigQuery's REST API. A request that isn't the
// BigQuery API (the emulator's calls to Cloud Storage) is passed on.
func (g *Guard) WrapBigQuery(next http.Handler) http.Handler {
	return g.wrap(next, g.checkPaths("bigquery", bigqueryRoute), "")
}

// checkPaths turns a route function into a check: covered says the request
// is one the guard maps; a covered request with no checks needs a caller.
func (g *Guard) checkPaths(service string, route func(r *http.Request, body []byte) ([]routeCheck, bool)) func(Principal, *http.Request) error {
	return func(p Principal, r *http.Request) error {
		if p.Admin && g.opts.ServiceEnabled == nil {
			return nil
		}
		var body []byte
		if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
			var err error
			if body, err = io.ReadAll(io.LimitReader(r.Body, maxRESTBody+1)); err != nil {
				return nil
			}
			r.Body = readCloser{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
			if len(body) > maxRESTBody {
				return &Error{Principal: p, message: "gcp-local checks IAM on requests under 16 MB only."}
			}
		}
		checks, covered := route(r, body)
		if !covered {
			return nil
		}
		if g.opts.ServiceEnabled != nil && service != "serviceusage" {
			for _, c := range checks {
				if err := g.checkServiceResource(service, c.resource); err != nil {
					return err
				}
			}
		}
		if p.Admin {
			return nil
		}
		if len(checks) == 0 && p.Anonymous() {
			return unauthError("", "", p, unauthenticated)
		}
		for _, c := range checks {
			if e := g.check(p, c.perm, c.resource, c.collections, nil); e != nil {
				return e
			}
		}
		return nil
	}
}

// ---- Cloud DNS ----

// dnsCollections maps a path's collection to the permission's.
var dnsCollections = map[string]string{
	"managedZones": "managedZones", "rrsets": "resourceRecordSets", "changes": "changes", "dnsKeys": "dnsKeys",
	"policies": "policies", "responsePolicies": "responsePolicies", "responsePolicyRules": "responsePolicyRules",
}

// dnsRoute maps a Cloud DNS request: /dns/v1/projects/P/managedZones/Z/rrsets
// (v1beta2 the same, and the Terraform endpoint's /v1/dns/ forms).
func dnsRoute(r *http.Request) ([]routeCheck, bool) {
	path := r.URL.Path
	for _, prefix := range []string{"/dns/v1beta2/", "/dns/v1/", "/v1/dns/v1beta2/", "/v1/dns/v1/", "/v1/dns/"} {
		if rest, ok := strings.CutPrefix(path, prefix); ok {
			path = rest
			break
		}
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) < 2 || segs[0] != "projects" {
		return nil, false
	}
	project, segs := segs[1], segs[2:]
	resource := "projects/" + project
	if len(segs) >= 2 && segs[0] == "locations" { // projects/P/locations/L/managedZones/...
		segs = segs[2:]
	}
	if len(segs) == 0 {
		return []routeCheck{{perm: "dns.projects.get", resource: resource}}, true
	}
	// IAM verbs ride on the last segment: managedZones/Z:getIamPolicy.
	if name, verb, ok := strings.Cut(segs[len(segs)-1], ":"); ok {
		switch verb {
		case "getIamPolicy", "setIamPolicy":
			if len(segs) == 2 && segs[0] == "managedZones" && name != "" {
				return []routeCheck{{perm: "dns.managedZones." + verb, resource: resource}}, true
			}
		case "testIamPermissions":
			return nil, true
		}
		return nil, false
	}
	// Walk the collections down the path: the last one names the permission,
	// and whether an ID follows it says if the request is on a member.
	collection, member := "", false
	for i := 0; i < len(segs); {
		name := segs[i]
		i++
		c, ok := dnsCollections[name]
		if name == "operations" && collection == "managedZones" {
			c, ok = "managedZoneOperations", true
		}
		if name == "rules" && collection == "responsePolicies" {
			c, ok = "responsePolicyRules", true
		}
		if !ok {
			return nil, false
		}
		collection, member = c, false
		if i < len(segs) {
			member = true
			i++
			if name == "rrsets" && i < len(segs) { // rrsets/NAME/TYPE
				i++
			}
		}
	}
	action := ""
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		action = "list"
		if member {
			action = "get"
		}
	case http.MethodPost:
		if !member {
			action = "create"
		}
	case http.MethodPatch, http.MethodPut:
		action = "update"
	case http.MethodDelete:
		action = "delete"
	}
	if action == "" {
		return nil, false
	}
	return []routeCheck{{perm: "dns." + collection + "." + action, resource: resource}}, true
}

// ---- BigQuery ----

var bigqueryCollections = []string{"datasets", "tables", "routines"}

// bigqueryRoute maps a BigQuery request: its path, and for a job or a query
// the tables it reads and writes.
func bigqueryRoute(r *http.Request, body []byte) ([]routeCheck, bool) {
	path := r.URL.Path
	upload := false
	switch {
	case strings.HasPrefix(path, "/bigquery/v2/"):
		path = strings.TrimPrefix(path, "/bigquery/v2")
	case strings.HasPrefix(path, "/upload/bigquery/v2/"):
		path, upload = strings.TrimPrefix(path, "/upload/bigquery/v2"), true
	case path == "/projects" || strings.HasPrefix(path, "/projects/"):
	default:
		return nil, false
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if segs[0] != "projects" {
		return nil, false
	}
	if len(segs) == 1 {
		return nil, true // the projects list: any caller
	}
	project, rest := segs[1], segs[2:]
	projectRes := "projects/" + project
	check := func(perm, resource string) []routeCheck {
		return []routeCheck{{perm: perm, resource: resource, collections: bigqueryCollections}}
	}
	if len(rest) == 0 {
		return nil, true
	}
	switch rest[0] {
	case "serviceAccount":
		return nil, true
	case "datasets":
		return bigqueryDatasets(r, project, rest[1:], check)
	case "queries":
		if r.Method == http.MethodPost {
			return append(check("bigquery.jobs.create", projectRes), queryReads(project, body)...), true
		}
		return check("bigquery.jobs.get", projectRes), true
	case "jobs":
		return bigqueryJobs(r, project, rest[1:], body, upload, check)
	}
	return nil, false
}

func bigqueryDatasets(r *http.Request, project string, rest []string, check func(perm, resource string) []routeCheck) ([]routeCheck, bool) {
	projectRes := "projects/" + project
	method := r.Method
	if len(rest) == 0 { // datasets
		if method == http.MethodPost {
			return check("bigquery.datasets.create", projectRes), true
		}
		return check("bigquery.datasets.get", projectRes), true
	}
	dataset := rest[0]
	res := projectRes + "/datasets/" + dataset
	if len(rest) == 1 {
		switch method {
		case http.MethodGet:
			return check("bigquery.datasets.get", res), true
		case http.MethodPatch, http.MethodPut:
			return check("bigquery.datasets.update", res), true
		case http.MethodDelete:
			return check("bigquery.datasets.delete", res), true
		}
		return nil, false
	}
	kind := rest[1]
	if kind != "tables" && kind != "routines" && kind != "models" {
		return nil, false
	}
	perms := map[string]map[string]string{
		"tables":   {"list": "bigquery.tables.list", "create": "bigquery.tables.create", "get": "bigquery.tables.get", "update": "bigquery.tables.update", "delete": "bigquery.tables.delete"},
		"routines": {"list": "bigquery.routines.list", "create": "bigquery.routines.create", "get": "bigquery.routines.get", "update": "bigquery.routines.update", "delete": "bigquery.routines.delete"},
		"models":   {"list": "bigquery.models.list", "create": "bigquery.models.create", "get": "bigquery.models.getMetadata", "update": "bigquery.models.updateMetadata", "delete": "bigquery.models.delete"},
	}[kind]
	if len(rest) == 2 { // the collection
		if method == http.MethodPost {
			return check(perms["create"], res), true
		}
		return check(perms["list"], res), true
	}
	name, verb, _ := strings.Cut(rest[2], ":")
	member := res + "/" + kind + "/" + name
	if verb != "" { // getIamPolicy, setIamPolicy, testIamPermissions
		switch verb {
		case "getIamPolicy":
			if kind == "tables" {
				return check("bigquery.tables.getIamPolicy", member), true
			}
			return check(perms["get"], member), true
		case "setIamPolicy":
			if kind == "tables" {
				return check("bigquery.tables.setIamPolicy", member), true
			}
			return check(perms["update"], member), true
		}
		return nil, true
	}
	if len(rest) == 4 && kind == "tables" {
		switch {
		case rest[3] == "data" && method == http.MethodGet:
			return check("bigquery.tables.getData", member), true
		case rest[3] == "insertAll" && method == http.MethodPost:
			return check("bigquery.tables.updateData", member), true
		}
		return nil, false
	}
	switch method {
	case http.MethodGet:
		return check(perms["get"], member), true
	case http.MethodPatch, http.MethodPut:
		return check(perms["update"], member), true
	case http.MethodDelete:
		return check(perms["delete"], member), true
	}
	return nil, false
}

func bigqueryJobs(r *http.Request, project string, rest []string, body []byte, upload bool,
	check func(perm, resource string) []routeCheck) ([]routeCheck, bool) {
	projectRes := "projects/" + project
	switch {
	case len(rest) == 0 && r.Method == http.MethodPost:
		out := check("bigquery.jobs.create", projectRes)
		if upload {
			return out, true // the load's destination is in the upload's metadata
		}
		return append(out, jobTables(project, body)...), true
	case len(rest) == 0:
		return check("bigquery.jobs.list", projectRes), true
	case len(rest) == 1:
		return check("bigquery.jobs.get", projectRes), true
	case len(rest) == 2 && rest[1] == "cancel":
		return check("bigquery.jobs.update", projectRes), true
	}
	return check("bigquery.jobs.get", projectRes), true
}

// tableRef is a table named in a job.
type tableRef struct{ project, dataset, table string }

func (t tableRef) resource() string {
	return "projects/" + t.project + "/datasets/" + t.dataset + "/tables/" + t.table
}

// jobTables lists the checks a job's tables need: reads of its sources,
// writes of its destination. It reads the job configuration; a body that
// isn't one needs nothing more (the service rejects it).
func jobTables(project string, body []byte) []routeCheck {
	var job struct {
		Configuration struct {
			Query struct {
				Query          string `json:"query"`
				DefaultDataset *struct {
					ProjectID string `json:"projectId"`
					DatasetID string `json:"datasetId"`
				} `json:"defaultDataset"`
				DestinationTable *jsonTable `json:"destinationTable"`
			} `json:"query"`
			Load struct {
				DestinationTable *jsonTable `json:"destinationTable"`
			} `json:"load"`
			Copy struct {
				SourceTable      *jsonTable   `json:"sourceTable"`
				SourceTables     []*jsonTable `json:"sourceTables"`
				DestinationTable *jsonTable   `json:"destinationTable"`
			} `json:"copy"`
			Extract struct {
				SourceTable *jsonTable `json:"sourceTable"`
			} `json:"extract"`
		} `json:"configuration"`
	}
	if json.Unmarshal(body, &job) != nil {
		return nil
	}
	c := job.Configuration
	var out []routeCheck
	read := func(t tableRef) {
		out = append(out, routeCheck{perm: "bigquery.tables.getData", resource: t.resource(), collections: bigqueryCollections})
	}
	write := func(t tableRef) {
		out = append(out, routeCheck{perm: "bigquery.tables.updateData", resource: t.resource(), collections: bigqueryCollections})
	}
	if c.Query.Query != "" {
		dataset := ""
		if d := c.Query.DefaultDataset; d != nil {
			dataset = d.ProjectID + "." + d.DatasetID
			if d.ProjectID == "" {
				dataset = project + "." + d.DatasetID
			}
		}
		for _, t := range queryTables(project, dataset, c.Query.Query) {
			read(t)
		}
	}
	if t, ok := c.Query.DestinationTable.ref(project); ok {
		write(t)
	}
	if t, ok := c.Load.DestinationTable.ref(project); ok {
		write(t)
	}
	if t, ok := c.Copy.SourceTable.ref(project); ok {
		read(t)
	}
	for _, s := range c.Copy.SourceTables {
		if t, ok := s.ref(project); ok {
			read(t)
		}
	}
	if t, ok := c.Copy.DestinationTable.ref(project); ok {
		write(t)
	}
	if t, ok := c.Extract.SourceTable.ref(project); ok {
		read(t)
	}
	return out
}

type jsonTable struct {
	ProjectID string `json:"projectId"`
	DatasetID string `json:"datasetId"`
	TableID   string `json:"tableId"`
}

func (t *jsonTable) ref(project string) (tableRef, bool) {
	if t == nil || t.DatasetID == "" || t.TableID == "" {
		return tableRef{}, false
	}
	if t.ProjectID != "" {
		project = t.ProjectID
	}
	return tableRef{project, t.DatasetID, t.TableID}, true
}

// queryReads is queryTables for a jobs.query request body.
func queryReads(project string, body []byte) []routeCheck {
	var q struct {
		Query          string `json:"query"`
		DefaultDataset *struct {
			ProjectID string `json:"projectId"`
			DatasetID string `json:"datasetId"`
		} `json:"defaultDataset"`
	}
	if json.Unmarshal(body, &q) != nil {
		return nil
	}
	dataset := ""
	if d := q.DefaultDataset; d != nil {
		dataset = project + "." + d.DatasetID
		if d.ProjectID != "" {
			dataset = d.ProjectID + "." + d.DatasetID
		}
	}
	var out []routeCheck
	for _, t := range queryTables(project, dataset, q.Query) {
		out = append(out, routeCheck{perm: "bigquery.tables.getData", resource: t.resource(), collections: bigqueryCollections})
	}
	return out
}

var (
	fromTable = regexp.MustCompile("(?i)\\b(?:from|join)\\s+(`[^`]+`|[A-Za-z0-9_\\-]+(?:[.:][A-Za-z0-9_\\-*$]+){0,2})")
	cteName   = regexp.MustCompile(`(?i)(?:\bwith|,)\s+(?:recursive\s+)?([A-Za-z_][A-Za-z0-9_]*)\s+as\s*\(`)
)

// queryTables lists the tables a query reads: the names after FROM and JOIN,
// qualified with the job's project and default dataset (as "project.dataset")
// where the query leaves them out. It reads SQL by pattern, not by parsing,
// so a table named any other way (a subquery's alias, a function's argument)
// isn't found; names of WITH queries and INFORMATION_SCHEMA views are left
// out.
func queryTables(project, defaultDataset, sql string) []tableRef {
	ctes := map[string]bool{}
	for _, m := range cteName.FindAllStringSubmatch(sql, -1) {
		ctes[strings.ToLower(m[1])] = true
	}
	seen := map[tableRef]bool{}
	var out []tableRef
	for _, m := range fromTable.FindAllStringSubmatch(sql, -1) {
		name := strings.Trim(m[1], "`")
		if strings.Contains(strings.ToUpper(name), "INFORMATION_SCHEMA") || strings.EqualFold(name, "unnest") {
			continue
		}
		name = strings.Replace(name, ":", ".", 1) // legacy project:dataset.table
		parts := strings.Split(name, ".")
		var t tableRef
		switch len(parts) {
		case 3:
			t = tableRef{parts[0], parts[1], parts[2]}
		case 2:
			t = tableRef{project, parts[0], parts[1]}
		case 1:
			if ctes[strings.ToLower(parts[0])] || defaultDataset == "" {
				continue
			}
			p, d, _ := strings.Cut(defaultDataset, ".")
			t = tableRef{p, d, parts[0]}
		default:
			continue
		}
		if t.table == "" || strings.HasPrefix(t.table, "(") || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// WrapServiceUsage checks the Service Usage beta REST endpoints. The v1 API
// uses the protobuf method table.
func (g *Guard) WrapServiceUsage(next http.Handler) http.Handler {
	return g.wrap(next, g.checkPaths("serviceusage", func(r *http.Request, _ []byte) ([]routeCheck, bool) {
		p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(p) < 5 || !strings.HasPrefix(p[0], "v1") || p[1] != "projects" || p[3] != "services" {
			return nil, false
		}
		resource := "projects/" + p[2]
		if strings.HasSuffix(r.URL.Path, ":generateServiceIdentity") {
			return []routeCheck{{perm: "serviceusage.services.enable", resource: resource}}, true
		}
		if len(p) < 6 || p[5] != "consumerQuotaMetrics" {
			return nil, false
		}
		permission := "serviceusage.quotas.get"
		if r.Method != http.MethodGet {
			permission = "serviceusage.quotas.update"
		}
		return []routeCheck{{perm: permission, resource: resource}}, true
	}), "serviceusage")
}
