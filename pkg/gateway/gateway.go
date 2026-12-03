// Package gateway answers the Google APIs local-stack doesn't run as a full
// service. `local-stack terraform` points every such API at
// http://<gateway>/<api>/v1/, where <api> is the provider setting's name
// without "_custom_endpoint". The gateway serves read-only project lookups
// (Resource Manager projects.get and Cloud Billing billingInfo, which
// data "google_project" reads and most Terraform configs use), and answers
// everything else with 501 naming the API, so a local run never falls through
// to real Google Cloud. It also stores project IAM policies (Resource
// Manager getIamPolicy/setIamPolicy), which google_project_iam_* resources
// manage.
package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"cloud.google.com/go/iam/apiv1/iampb"
	rpccode "google.golang.org/genproto/googleapis/rpc/code"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"local-stack/pkg/iampolicy"
	"local-stack/pkg/localstack"
)

// Gateway serves the gateway port.
type Gateway struct {
	stateDir string
	mu       sync.Mutex
	dbs      map[string]*sql.DB
}

// New returns the gateway. stateDir is where project state lives; project
// numbers are resolved against the projects found there.
func New(stateDir string) *Gateway {
	return &Gateway{stateDir: stateDir, dbs: map[string]*sql.DB{}}
}

// Close closes the project databases opened for IAM policies.
func (g *Gateway) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	var errs []error
	for _, db := range g.dbs {
		errs = append(errs, db.Close())
	}
	g.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect || r.URL.Host != "" {
		refuseProxy(w, r)
		return
	}
	api, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if strings.Contains(api, "resource_manager") && r.Method == http.MethodPost {
		if id, verb, ok := projectPolicyPath(rest); ok {
			g.serveProjectPolicy(w, r, id, verb)
			return
		}
	}
	if strings.Contains(api, "resource_manager") && r.Method == http.MethodGet {
		if version, id, ok := projectPath(rest); ok {
			// The path's version can be the placeholder from the endpoint
			// URL, so a v3 setting's name decides the response shape.
			if strings.HasSuffix(api, "3") {
				version = "v3"
			}
			serveProject(w, g.stateDir, version, id)
			return
		}
	}
	if api == "cloud_billing" && r.Method == http.MethodGet {
		if id, ok := billingInfoPath(rest); ok {
			serveBillingInfo(w, g.stateDir, id)
			return
		}
	}
	setting := "unknown endpoint setting"
	if api != "" && !versionSegment.MatchString(api) {
		setting = "endpoint setting " + api + "_custom_endpoint"
	}
	writeError(w, http.StatusNotImplemented, "UNIMPLEMENTED",
		fmt.Sprintf("local-stack doesn't emulate this API: %s %s (%s).", r.Method, r.URL.Path, setting))
}

// projectPolicyPath matches "<version>/projects/{id}:getIamPolicy" (or
// setIamPolicy, testIamPermissions).
func projectPolicyPath(rest string) (id, verb string, ok bool) {
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[1] != "projects" || !versionSegment.MatchString(parts[0]) {
		return "", "", false
	}
	id, verb, ok = strings.Cut(parts[2], ":")
	switch verb {
	case "getIamPolicy", "setIamPolicy", "testIamPermissions":
		return id, verb, ok && id != ""
	}
	return "", "", false
}

// serveProjectPolicy answers a project's IAM policy calls. Policies are
// stored, not enforced.
func (g *Gateway) serveProjectPolicy(w http.ResponseWriter, r *http.Request, idOrNumber, verb string) {
	id, ok := resolveProject(g.stateDir, idOrNumber)
	if !ok {
		writeError(w, http.StatusForbidden, "PERMISSION_DENIED",
			fmt.Sprintf("Project %q not found or permission denied.", idOrNumber))
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Couldn't read the request body.")
		return
	}
	var req struct {
		Policy      json.RawMessage `json:"policy"`
		UpdateMask  string          `json:"updateMask"`
		Permissions []string        `json:"permissions"`
	}
	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &req); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid JSON body: "+err.Error()+".")
			return
		}
	}
	if verb == "testIamPermissions" {
		writeJSON(w, http.StatusOK, map[string]any{"permissions": req.Permissions})
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	db, err := g.db(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	resource := "projects/" + id
	var p *iampb.Policy
	if verb == "getIamPolicy" {
		p, err = iampolicy.Get(db, resource, nil)
	} else {
		var in iampb.Policy
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(req.Policy, &in); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid policy JSON: "+err.Error()+".")
			return
		}
		var mask *fieldmaskpb.FieldMask
		if req.UpdateMask != "" {
			mask = &fieldmaskpb.FieldMask{Paths: strings.Split(req.UpdateMask, ",")}
		}
		p, err = iampolicy.Set(db, resource, &in, mask, nil)
	}
	if err != nil {
		st := status.Convert(err)
		code := map[string]int{"INVALID_ARGUMENT": 400, "ABORTED": 409}[rpcStatus(st.Code())]
		if code == 0 {
			code = http.StatusInternalServerError
		}
		writeError(w, code, rpcStatus(st.Code()), st.Message())
		return
	}
	out, err := protojson.Marshal(p)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.Write(out)
}

// db returns a project's database. Callers hold g.mu.
func (g *Gateway) db(project string) (*sql.DB, error) {
	if db, ok := g.dbs[project]; ok {
		return db, nil
	}
	db, err := localstack.OpenProjectDB(g.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := iampolicy.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	g.dbs[project] = db
	return db, nil
}

// refuseProxy answers a request sent to the gateway as an HTTP proxy.
// `local-stack terraform` sets HTTPS_PROXY to the gateway, so any call that
// would leave the machine (an aliased provider block the override doesn't
// reach, a token exchange, a remote state read) fails here instead of reaching
// real Google Cloud. Go reports a refused CONNECT by its status text, so the
// explanation goes in the status line.
func refuseProxy(w http.ResponseWriter, r *http.Request) {
	host := strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f {
			return -1
		}
		return c
	}, r.Host)
	msg := fmt.Sprintf("local-stack blocked a call to %s: local runs can only reach local-stack", host)
	if r.Method != http.MethodConnect {
		writeError(w, http.StatusForbidden, "PERMISSION_DENIED", msg+".")
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, msg, http.StatusForbidden)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	fmt.Fprintf(buf, "HTTP/1.1 403 %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", msg)
	buf.Flush()
}

// versionSegment matches API version path segments: v1, v1beta1, v3alpha.
var versionSegment = regexp.MustCompile(`^v[0-9]+([a-z]+[0-9]*)?$`)

// projectPath matches "<version>/projects/{id}".
func projectPath(rest string) (version, id string, ok bool) {
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[1] != "projects" || !versionSegment.MatchString(parts[0]) || parts[2] == "" {
		return "", "", false
	}
	return parts[0], parts[2], true
}

// resolveProject maps a project ID or number to a project ID. Every valid
// project ID exists: local-stack creates project state on first use. A number
// resolves only if a project with that number has state already.
func resolveProject(stateDir, idOrNumber string) (string, bool) {
	if localstack.ValidateProjectID(idOrNumber) == nil {
		return idOrNumber, true
	}
	projects, _ := localstack.ListProjects(stateDir)
	for _, p := range projects {
		if localstack.ProjectNumber(p) == idOrNumber {
			return p, true
		}
	}
	return "", false
}

func serveProject(w http.ResponseWriter, stateDir, version, idOrNumber string) {
	id, ok := resolveProject(stateDir, idOrNumber)
	if !ok {
		writeError(w, http.StatusForbidden, "PERMISSION_DENIED",
			fmt.Sprintf("Project %q not found or permission denied.", idOrNumber))
		return
	}
	number := localstack.ProjectNumber(id)
	var body any
	if version != "v3" {
		body = map[string]any{
			"projectId":      id,
			"projectNumber":  number,
			"name":           id,
			"lifecycleState": "ACTIVE",
		}
	} else {
		body = map[string]any{
			"name":        "projects/" + number,
			"projectId":   id,
			"displayName": id,
			"state":       "ACTIVE",
		}
	}
	writeJSON(w, http.StatusOK, body)
}

// billingInfoPath matches "<version>/projects/{id}/billingInfo".
func billingInfoPath(rest string) (string, bool) {
	parts := strings.Split(rest, "/")
	if len(parts) != 4 || !versionSegment.MatchString(parts[0]) || parts[1] != "projects" || parts[3] != "billingInfo" {
		return "", false
	}
	return parts[2], true
}

// serveBillingInfo answers a project's billing lookup (data "google_project"
// reads it): local projects have no billing account.
func serveBillingInfo(w http.ResponseWriter, stateDir, idOrNumber string) {
	id, ok := resolveProject(stateDir, idOrNumber)
	if !ok {
		writeError(w, http.StatusForbidden, "PERMISSION_DENIED",
			fmt.Sprintf("Project %q not found or permission denied.", idOrNumber))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":           "projects/" + id + "/billingInfo",
		"projectId":      id,
		"billingEnabled": false,
	})
}

func writeError(w http.ResponseWriter, code int, status, msg string) {
	writeJSON(w, code, map[string]any{"error": map[string]any{"code": code, "message": msg, "status": status}})
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(body)
}

// rpcStatus is a gRPC code's name as Google's REST errors write it (NOT_FOUND).
func rpcStatus(c codes.Code) string { return rpccode.Code(c).String() }
