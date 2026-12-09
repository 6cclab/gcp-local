package iam

// Workload identity federation's pools and providers: the IAM API's
// projects.locations.workloadIdentityPools resources, served as REST on the
// IAM port (they have no gRPC service). Creating, updating and deleting
// return long-running operations that are already done. Deleted pools and
// providers stay for 30 days and can be undeleted, as in IAM. The caller
// isn't permission-checked beyond a known token under enforcement.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// federationWindow is how long a deleted pool or provider can be undeleted.
const federationWindow = 30 * 24 * time.Hour

const federationSchema = `
CREATE TABLE iam_wif_pools (
	name       TEXT PRIMARY KEY,
	spec       TEXT NOT NULL,
	deleted_at INTEGER
);
CREATE TABLE iam_wif_providers (
	name       TEXT PRIMARY KEY,
	pool       TEXT NOT NULL,
	spec       TEXT NOT NULL,
	deleted_at INTEGER
);
CREATE TABLE iam_wif_operations (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
`

type wifPool struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
	State       string `json:"state"`
	Mode        string `json:"mode,omitempty"`
	Disabled    bool   `json:"disabled,omitempty"`
	ExpireTime  string `json:"expireTime,omitempty"`
}

type wifProvider struct {
	Name               string            `json:"name"`
	DisplayName        string            `json:"displayName,omitempty"`
	Description        string            `json:"description,omitempty"`
	State              string            `json:"state"`
	Disabled           bool              `json:"disabled,omitempty"`
	AttributeMapping   map[string]string `json:"attributeMapping,omitempty"`
	AttributeCondition string            `json:"attributeCondition,omitempty"`
	Oidc               *wifOIDC          `json:"oidc,omitempty"`
	Aws                *wifAWS           `json:"aws,omitempty"`
	Saml               map[string]any    `json:"saml,omitempty"`
	X509               map[string]any    `json:"x509,omitempty"`
	ExpireTime         string            `json:"expireTime,omitempty"`
}

type wifOIDC struct {
	IssuerURI        string   `json:"issuerUri,omitempty"`
	AllowedAudiences []string `json:"allowedAudiences,omitempty"`
	JwksJSON         string   `json:"jwksJson,omitempty"`
}

type wifAWS struct {
	AccountID string `json:"accountId,omitempty"`
}

var wifID = regexp.MustCompile(`^[a-z0-9-]{4,32}$`)

// wifPath is a parsed request path below /v1/projects/P/locations/global.
type wifPath struct {
	Project   string
	Pool      string // "" for the pools collection
	Provider  string // "" unless the path is under providers
	Providers bool   // the providers collection of Pool
	Operation string
	Verb      string // "undelete" or "listAttestationRules"
}

// parseWIFPath recognises the workload identity federation routes:
//
//	projects/P/locations/global/workloadIdentityPools[/POOL[:undelete]]
//	.../POOL/providers[/PROVIDER[:undelete]]
//	.../POOL/operations/OP and .../POOL/providers/PROVIDER/operations/OP
func parseWIFPath(path string) (wifPath, bool) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) < 5 || segs[0] != "projects" || segs[2] != "locations" || segs[3] != "global" || segs[4] != "workloadIdentityPools" {
		return wifPath{}, false
	}
	p := wifPath{Project: segs[1]}
	last := segs[len(segs)-1]
	if name, verb, ok := strings.Cut(last, ":"); ok {
		if verb != "undelete" && verb != "listAttestationRules" {
			return wifPath{}, false
		}
		segs[len(segs)-1], p.Verb = name, verb
	}
	rest := segs[5:]
	switch {
	case len(rest) == 0:
	case len(rest) == 1:
		p.Pool = rest[0]
	case len(rest) == 2 && rest[1] == "providers":
		p.Pool, p.Providers = rest[0], true
	case len(rest) == 3 && rest[1] == "providers":
		p.Pool, p.Provider = rest[0], rest[2]
	case len(rest) == 3 && rest[1] == "operations":
		p.Pool, p.Operation = rest[0], rest[2]
	case len(rest) == 5 && rest[1] == "providers" && rest[3] == "operations":
		p.Pool, p.Provider, p.Operation = rest[0], rest[2], rest[4]
	default:
		return wifPath{}, false
	}
	if p.Verb != "" && (p.Pool == "" || p.Providers || p.Operation != "") {
		return wifPath{}, false
	}
	return p, true
}

func (p wifPath) poolName(project string) string {
	return "projects/" + project + "/locations/global/workloadIdentityPools/" + p.Pool
}

func (p wifPath) providerName(project string) string {
	return p.poolName(project) + "/providers/" + p.Provider
}

// wifError is a failed request.
type wifError struct {
	code   int
	status string
	msg    string
}

func (e *wifError) Error() string { return e.msg }

func wifErr(code int, status, format string, args ...any) *wifError {
	return &wifError{code, status, fmt.Sprintf(format, args...)}
}

// serveFederation answers a workload identity federation request; false
// means the path isn't one.
func (s *Service) serveFederation(w http.ResponseWriter, r *http.Request) bool {
	path, ok := strings.CutPrefix(r.URL.Path, "/v1/")
	if !ok {
		return false
	}
	p, ok := parseWIFPath(path)
	if !ok {
		return false
	}
	body := map[string]any{}
	if r.Method == http.MethodPost || r.Method == http.MethodPatch {
		data, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err == nil && len(strings.TrimSpace(string(data))) > 0 {
			err = json.Unmarshal(data, &body)
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errBody(http.StatusBadRequest, "INVALID_ARGUMENT", "The request body isn't valid JSON."))
			return true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	project, found := gcplocal.ResolveProject(s.stateDir, p.Project)
	if !found {
		writeJSON(w, http.StatusNotFound, errBody(http.StatusNotFound, "NOT_FOUND", "Project "+p.Project+" doesn't exist."))
		return true
	}
	db, err := s.db(project)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody(500, "INTERNAL", err.Error()))
		return true
	}
	out, werr := s.federationCall(db, project, p, r, body)
	if werr != nil {
		writeJSON(w, werr.code, errBody(werr.code, werr.status, werr.msg))
		return true
	}
	writeJSON(w, http.StatusOK, out)
	return true
}

// present puts the project's number in a resource name, as IAM returns it.
func present(name, project string) string {
	return strings.Replace(name, "projects/"+project+"/", "projects/"+gcplocal.ProjectNumber(project)+"/", 1)
}

// federationCall runs one request. Callers hold s.mu.
func (s *Service) federationCall(db *sql.DB, project string, p wifPath, r *http.Request, body map[string]any) (any, *wifError) {
	q := r.URL.Query()
	switch {
	case p.Operation != "":
		if r.Method != http.MethodGet {
			return nil, wifErr(405, "UNIMPLEMENTED", "Operations can only be read.")
		}
		var spec string
		name := "projects/" + project + strings.TrimPrefix(r.URL.Path, "/v1/projects/"+p.Project)
		if err := db.QueryRow(`SELECT spec FROM iam_wif_operations WHERE name = ?`, name).Scan(&spec); err != nil {
			return nil, wifErr(404, "NOT_FOUND", "Operation %s not found.", strings.TrimPrefix(r.URL.Path, "/v1/"))
		}
		return json.RawMessage(spec), nil
	case p.Pool == "":
		switch r.Method {
		case http.MethodPost:
			return s.createPool(db, project, q.Get("workloadIdentityPoolId"), body)
		case http.MethodGet:
			return s.listPools(db, project, q)
		}
	case p.Providers || p.Provider != "":
		return s.providerCall(db, project, p, r, body)
	default:
		switch {
		case r.Method == http.MethodGet && p.Verb == "":
			pool, err := s.loadPool(db, p.poolName(project))
			if err != nil {
				return nil, err
			}
			return presentPool(pool, project), nil
		case r.Method == http.MethodGet && p.Verb == "listAttestationRules":
			// The provider reads a pool's attestation rules (trust domain
			// pools). gcp-local has none to keep.
			if _, err := s.loadPool(db, p.poolName(project)); err != nil {
				return nil, err
			}
			return map[string]any{"attestationRules": []any{}}, nil
		case r.Method == http.MethodPatch && p.Verb == "":
			return s.patchPool(db, project, p, q.Get("updateMask"), body)
		case r.Method == http.MethodDelete && p.Verb == "":
			return s.deletePool(db, project, p)
		case r.Method == http.MethodPost && p.Verb == "undelete":
			return s.undeletePool(db, project, p)
		}
	}
	return nil, wifErr(404, "NOT_FOUND", "gcp-local doesn't emulate %s %s.", r.Method, r.URL.Path)
}

func presentPool(p *wifPool, project string) *wifPool {
	out := *p
	out.Name = present(out.Name, project)
	return &out
}

func presentProvider(p *wifProvider, project string) *wifProvider {
	out := *p
	out.Name = present(out.Name, project)
	return &out
}

// operation records a finished long-running operation and returns it.
func (s *Service) operation(db *sql.DB, project, parent, typeName string, resource any) (any, *wifError) {
	name := parent + "/operations/" + uuid.NewString()
	res, _ := json.Marshal(resource)
	var fields map[string]any
	json.Unmarshal(res, &fields)
	fields["@type"] = "type.googleapis.com/google.iam.v1." + typeName
	op := map[string]any{
		"name": present(name, project), "done": true,
		"metadata": map[string]any{"@type": "type.googleapis.com/google.iam.v1." + typeName + "OperationMetadata"},
		"response": fields,
	}
	data, _ := json.Marshal(op)
	if _, err := db.Exec(`INSERT INTO iam_wif_operations (name, spec) VALUES (?, ?)`, name, string(data)); err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	return json.RawMessage(data), nil
}

// ---- Pools ----

func checkWIFID(kind, id string) *wifError {
	if !wifID.MatchString(id) || strings.HasPrefix(id, "gcp-") {
		return wifErr(400, "INVALID_ARGUMENT", "Invalid %s ID %q: use 4 to 32 lowercase letters, digits and hyphens, not starting with gcp-.", kind, id)
	}
	return nil
}

func checkWIFText(displayName, description string) *wifError {
	if len(displayName) > 32 {
		return wifErr(400, "INVALID_ARGUMENT", "The display name can be at most 32 characters.")
	}
	if len(description) > 256 {
		return wifErr(400, "INVALID_ARGUMENT", "The description can be at most 256 characters.")
	}
	return nil
}

// loadPool reads a pool. A pool deleted more than 30 days ago is gone.
func (s *Service) loadPool(db *sql.DB, name string) (*wifPool, *wifError) {
	var spec string
	var deleted sql.NullInt64
	err := db.QueryRow(`SELECT spec, deleted_at FROM iam_wif_pools WHERE name = ?`, name).Scan(&spec, &deleted)
	if err == sql.ErrNoRows || (err == nil && deleted.Valid && !s.now().Before(time.Unix(deleted.Int64, 0).Add(federationWindow))) {
		return nil, wifErr(404, "NOT_FOUND", "Requested entity was not found.")
	}
	if err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	var p wifPool
	if err := json.Unmarshal([]byte(spec), &p); err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	return &p, nil
}

func savePool(db *sql.DB, p *wifPool, deleted *time.Time) error {
	data, _ := json.Marshal(p)
	var at any
	if deleted != nil {
		at = deleted.Unix()
	}
	_, err := db.Exec(`INSERT INTO iam_wif_pools (name, spec, deleted_at) VALUES (?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec, deleted_at = excluded.deleted_at`, p.Name, string(data), at)
	return err
}

func (s *Service) createPool(db *sql.DB, project, id string, body map[string]any) (any, *wifError) {
	if e := checkWIFID("pool", id); e != nil {
		return nil, e
	}
	var in wifPool
	if e := decodeInto(body, &in); e != nil {
		return nil, e
	}
	if e := checkWIFText(in.DisplayName, in.Description); e != nil {
		return nil, e
	}
	p := &wifPool{Name: "projects/" + project + "/locations/global/workloadIdentityPools/" + id,
		DisplayName: in.DisplayName, Description: in.Description, Disabled: in.Disabled, State: "ACTIVE", Mode: in.Mode}
	if p.Mode == "" {
		p.Mode = "FEDERATION_ONLY"
	}
	if _, e := s.loadPool(db, p.Name); e == nil {
		return nil, wifErr(409, "ALREADY_EXISTS", "Requested entity already exists")
	}
	if err := savePool(db, p, nil); err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	return s.operation(db, project, p.Name, "WorkloadIdentityPool", presentPool(p, project))
}

func decodeInto(body map[string]any, dst any) *wifError {
	data, _ := json.Marshal(body)
	if err := json.Unmarshal(data, dst); err != nil {
		return wifErr(400, "INVALID_ARGUMENT", "The request body doesn't match the resource: %v.", err)
	}
	return nil
}

func (s *Service) listPools(db *sql.DB, project string, q url.Values) (any, *wifError) {
	size, token := pageParams(q)
	showDeleted := q.Get("showDeleted") == "true"
	rows, err := db.Query(`SELECT name FROM iam_wif_pools WHERE name > ? ORDER BY name`, token)
	if err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	var names []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	out := map[string]any{}
	pools := []*wifPool{}
	for _, n := range names {
		p, e := s.loadPool(db, n)
		if e != nil || (p.State == "DELETED" && !showDeleted) {
			continue
		}
		if len(pools) == size {
			out["nextPageToken"] = pools[len(pools)-1].Name
			break
		}
		pools = append(pools, p)
	}
	for i, p := range pools {
		pools[i] = presentPool(p, project)
	}
	out["workloadIdentityPools"] = pools
	return out, nil
}

// pageParams reads pageSize (default 50, at most 1000) and pageToken.
func pageParams(q url.Values) (int, string) {
	size, _ := strconv.Atoi(q.Get("pageSize"))
	if size <= 0 || size > 1000 {
		size = 50
	}
	return size, q.Get("pageToken")
}

func (s *Service) patchPool(db *sql.DB, project string, p wifPath, mask string, body map[string]any) (any, *wifError) {
	cur, e := s.loadPool(db, p.poolName(project))
	if e != nil {
		return nil, e
	}
	if cur.State == "DELETED" {
		return nil, wifErr(400, "FAILED_PRECONDITION", "The pool is deleted: undelete it first.")
	}
	next := *cur
	if e := patchJSON(cur, &next, body, mask, "name", "state", "expireTime"); e != nil {
		return nil, e
	}
	if e := checkWIFText(next.DisplayName, next.Description); e != nil {
		return nil, e
	}
	if err := savePool(db, &next, nil); err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	return s.operation(db, project, next.Name, "WorkloadIdentityPool", presentPool(&next, project))
}

func (s *Service) deletePool(db *sql.DB, project string, p wifPath) (any, *wifError) {
	cur, e := s.loadPool(db, p.poolName(project))
	if e != nil {
		return nil, e
	}
	now := s.now()
	cur.State, cur.ExpireTime = "DELETED", now.Add(federationWindow).UTC().Format(time.RFC3339)
	if err := savePool(db, cur, &now); err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	return s.operation(db, project, cur.Name, "WorkloadIdentityPool", presentPool(cur, project))
}

func (s *Service) undeletePool(db *sql.DB, project string, p wifPath) (any, *wifError) {
	cur, e := s.loadPool(db, p.poolName(project))
	if e != nil {
		return nil, e
	}
	if cur.State != "DELETED" {
		return nil, wifErr(400, "FAILED_PRECONDITION", "The pool isn't deleted.")
	}
	cur.State, cur.ExpireTime = "ACTIVE", ""
	if err := savePool(db, cur, nil); err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	return s.operation(db, project, cur.Name, "WorkloadIdentityPool", presentPool(cur, project))
}

// ---- Providers ----

func (s *Service) loadProvider(db *sql.DB, name string) (*wifProvider, *wifError) {
	var spec string
	var deleted sql.NullInt64
	err := db.QueryRow(`SELECT spec, deleted_at FROM iam_wif_providers WHERE name = ?`, name).Scan(&spec, &deleted)
	if err == sql.ErrNoRows || (err == nil && deleted.Valid && !s.now().Before(time.Unix(deleted.Int64, 0).Add(federationWindow))) {
		return nil, wifErr(404, "NOT_FOUND", "Requested entity was not found.")
	}
	if err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	var p wifProvider
	if err := json.Unmarshal([]byte(spec), &p); err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	return &p, nil
}

func saveProvider(db *sql.DB, pool string, p *wifProvider, deleted *time.Time) error {
	data, _ := json.Marshal(p)
	var at any
	if deleted != nil {
		at = deleted.Unix()
	}
	_, err := db.Exec(`INSERT INTO iam_wif_providers (name, pool, spec, deleted_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec, deleted_at = excluded.deleted_at`, p.Name, pool, string(data), at)
	return err
}

// validateProvider applies the rules of a provider's settings.
func validateProvider(p *wifProvider) *wifError {
	if e := checkWIFText(p.DisplayName, p.Description); e != nil {
		return e
	}
	kinds := 0
	for _, set := range []bool{p.Oidc != nil, p.Aws != nil, p.Saml != nil, p.X509 != nil} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		return wifErr(400, "INVALID_ARGUMENT", "A provider needs exactly one of oidc, aws, saml or x509.")
	}
	if p.Oidc != nil {
		u, err := url.Parse(p.Oidc.IssuerURI)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return wifErr(400, "INVALID_ARGUMENT", "oidc.issuer_uri must be a URL like https://issuer.example.com. gcp-local also takes http, for issuers that run locally.")
		}
		if p.Oidc.JwksJSON != "" {
			if _, err := parseJWKS([]byte(p.Oidc.JwksJSON)); err != nil {
				return wifErr(400, "INVALID_ARGUMENT", "oidc.jwks_json isn't a JSON Web Key Set: %v.", err)
			}
		}
	}
	if p.Aws != nil && !regexp.MustCompile(`^[0-9]{12}$`).MatchString(p.Aws.AccountID) {
		return wifErr(400, "INVALID_ARGUMENT", "aws.account_id must be a 12-digit AWS account ID.")
	}
	if len(p.AttributeMapping) > 0 {
		if _, ok := p.AttributeMapping["google.subject"]; !ok {
			return wifErr(400, "INVALID_ARGUMENT", "The attribute mapping must contain google.subject.")
		}
		if err := validateMapping(p.AttributeMapping); err != nil {
			return wifErr(400, "INVALID_ARGUMENT", "%v.", err)
		}
	}
	if p.AttributeCondition != "" {
		if err := validateCondition(p.AttributeCondition); err != nil {
			return wifErr(400, "INVALID_ARGUMENT", "%v.", err)
		}
	}
	return nil
}

func (s *Service) providerCall(db *sql.DB, project string, p wifPath, r *http.Request, body map[string]any) (any, *wifError) {
	pool, e := s.loadPool(db, p.poolName(project))
	if e != nil {
		return nil, e
	}
	q := r.URL.Query()
	if p.Providers {
		switch r.Method {
		case http.MethodPost:
			if pool.State != "ACTIVE" {
				return nil, wifErr(400, "FAILED_PRECONDITION", "The pool is deleted: undelete it first.")
			}
			return s.createProvider(db, project, p, q.Get("workloadIdentityPoolProviderId"), body)
		case http.MethodGet:
			return s.listProviders(db, project, p, q)
		}
		return nil, wifErr(404, "NOT_FOUND", "gcp-local doesn't emulate %s %s.", r.Method, r.URL.Path)
	}
	name := p.providerName(project)
	cur, e := s.loadProvider(db, name)
	if e != nil {
		return nil, e
	}
	switch {
	case r.Method == http.MethodGet && p.Verb == "":
		return presentProvider(cur, project), nil
	case r.Method == http.MethodPatch && p.Verb == "":
		if cur.State == "DELETED" {
			return nil, wifErr(400, "FAILED_PRECONDITION", "The provider is deleted: undelete it first.")
		}
		next := *cur
		if e := patchJSON(cur, &next, body, q.Get("updateMask"), "name", "state", "expireTime"); e != nil {
			return nil, e
		}
		if e := validateProvider(&next); e != nil {
			return nil, e
		}
		if err := saveProvider(db, p.Pool, &next, nil); err != nil {
			return nil, wifErr(500, "INTERNAL", "%v", err)
		}
		return s.operation(db, project, p.poolName(project)+"/providers/"+p.Provider, "WorkloadIdentityPoolProvider", presentProvider(&next, project))
	case r.Method == http.MethodDelete && p.Verb == "":
		now := s.now()
		cur.State, cur.ExpireTime = "DELETED", now.Add(federationWindow).UTC().Format(time.RFC3339)
		if err := saveProvider(db, p.Pool, cur, &now); err != nil {
			return nil, wifErr(500, "INTERNAL", "%v", err)
		}
		return s.operation(db, project, name, "WorkloadIdentityPoolProvider", presentProvider(cur, project))
	case r.Method == http.MethodPost && p.Verb == "undelete":
		if cur.State != "DELETED" {
			return nil, wifErr(400, "FAILED_PRECONDITION", "The provider isn't deleted.")
		}
		cur.State, cur.ExpireTime = "ACTIVE", ""
		if err := saveProvider(db, p.Pool, cur, nil); err != nil {
			return nil, wifErr(500, "INTERNAL", "%v", err)
		}
		return s.operation(db, project, name, "WorkloadIdentityPoolProvider", presentProvider(cur, project))
	}
	return nil, wifErr(404, "NOT_FOUND", "gcp-local doesn't emulate %s %s.", r.Method, r.URL.Path)
}

func (s *Service) createProvider(db *sql.DB, project string, p wifPath, id string, body map[string]any) (any, *wifError) {
	if e := checkWIFID("provider", id); e != nil {
		return nil, e
	}
	var in wifProvider
	if e := decodeInto(body, &in); e != nil {
		return nil, e
	}
	in.Name, in.State, in.ExpireTime = p.poolName(project)+"/providers/"+id, "ACTIVE", ""
	if e := validateProvider(&in); e != nil {
		return nil, e
	}
	if _, e := s.loadProvider(db, in.Name); e == nil {
		return nil, wifErr(409, "ALREADY_EXISTS", "Requested entity already exists")
	}
	if err := saveProvider(db, p.Pool, &in, nil); err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	return s.operation(db, project, in.Name, "WorkloadIdentityPoolProvider", presentProvider(&in, project))
}

func (s *Service) listProviders(db *sql.DB, project string, p wifPath, q url.Values) (any, *wifError) {
	size, token := pageParams(q)
	showDeleted := q.Get("showDeleted") == "true"
	rows, err := db.Query(`SELECT name FROM iam_wif_providers WHERE pool = ? AND name > ? ORDER BY name`, p.Pool, token)
	if err != nil {
		return nil, wifErr(500, "INTERNAL", "%v", err)
	}
	var names []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	out := map[string]any{}
	list := []*wifProvider{}
	for _, n := range names {
		if !strings.HasPrefix(n, p.poolName(project)+"/providers/") {
			continue
		}
		pr, e := s.loadProvider(db, n)
		if e != nil || (pr.State == "DELETED" && !showDeleted) {
			continue
		}
		if len(list) == size {
			out["nextPageToken"] = list[len(list)-1].Name
			break
		}
		list = append(list, pr)
	}
	for i, pr := range list {
		list[i] = presentProvider(pr, project)
	}
	out["workloadIdentityPoolProviders"] = list
	return out, nil
}

// patchJSON applies the fields of a PATCH body named in the update mask to
// next (a copy of cur). Mask paths are camelCase or snake_case, top level or
// one level down ("oidc.issuerUri"); an empty mask updates every field the
// body sets. The immutable fields can't change.
func patchJSON(cur, next any, body map[string]any, mask string, immutable ...string) *wifError {
	curJSON, _ := json.Marshal(cur)
	merged := map[string]any{}
	json.Unmarshal(curJSON, &merged)
	var paths []string
	for _, p := range strings.Split(mask, ",") {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, camelPath(p))
		}
	}
	if len(paths) == 0 {
		for k := range body {
			paths = append(paths, k)
		}
		sort.Strings(paths)
	}
	for _, path := range paths {
		top, sub, nested := strings.Cut(path, ".")
		for _, im := range immutable {
			if top == im {
				return wifErr(400, "INVALID_ARGUMENT", "Field %s can't be updated.", top)
			}
		}
		if !nested || top == "attributeMapping" {
			if top == "attributeMapping" && nested {
				// A mapping entry: google.subject, attribute.repo.
				sub = path[len("attributeMapping."):]
				cm, _ := merged[top].(map[string]any)
				if cm == nil {
					cm = map[string]any{}
				}
				bm, _ := body[top].(map[string]any)
				if v, ok := bm[sub]; ok {
					cm[sub] = v
				} else {
					delete(cm, sub)
				}
				merged[top] = cm
				continue
			}
			if v, ok := body[top]; ok {
				merged[top] = v
			} else {
				delete(merged, top)
			}
			continue
		}
		cm, _ := merged[top].(map[string]any)
		if cm == nil {
			cm = map[string]any{}
		}
		bm, _ := body[top].(map[string]any)
		if v, ok := bm[sub]; ok {
			cm[sub] = v
		} else {
			delete(cm, sub)
		}
		merged[top] = cm
	}
	data, _ := json.Marshal(merged)
	if err := json.Unmarshal(data, next); err != nil {
		return wifErr(400, "INVALID_ARGUMENT", "The update doesn't match the resource: %v.", err)
	}
	return nil
}

// camelPath turns snake_case mask paths ("oidc.issuer_uri") into the
// camelCase the JSON uses, leaving attribute mapping keys alone.
func camelPath(path string) string {
	if strings.HasPrefix(path, "attribute_mapping.") || strings.HasPrefix(path, "attributeMapping.") {
		return "attributeMapping." + path[strings.Index(path, ".")+1:]
	}
	parts := strings.Split(path, ".")
	for i, p := range parts {
		words := strings.Split(p, "_")
		for j := 1; j < len(words); j++ {
			if words[j] != "" {
				words[j] = strings.ToUpper(words[j][:1]) + words[j][1:]
			}
		}
		parts[i] = strings.Join(words, "")
	}
	return strings.Join(parts, ".")
}
