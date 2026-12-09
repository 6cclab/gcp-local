// Package gateway answers the Google APIs gcp-local doesn't run as a full
// service. `stackyard gcp terraform` points every such API at
// http://<gateway>/<api>/v1/, where <api> is the provider setting's name
// without "_custom_endpoint". The gateway serves Resource Manager projects,
// project IAM policies and mounted APIs. Unsupported calls return 501, so a
// local run never falls through to Google Cloud.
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
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	rpccode "google.golang.org/genproto/googleapis/rpc/code"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/hierarchy"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

// Gateway serves the gateway port.
type Gateway struct {
	stateDir      string
	now           func() time.Time
	hosting       *firebaseHosting
	mu            sync.Mutex
	dbs           map[string]*sql.DB
	mounted       map[string]http.Handler
	guard         *iamcheck.Guard
	billing       http.Handler
	unlinkProject func(string) error
	hier          *hierarchy.Handler

	applyDatabaseRules func(instance string, rules json.RawMessage) error
}

// SetGuard makes the gateway check callers of the project IAM policy calls
// (getIamPolicy and setIamPolicy) against the project's policy: IAM
// enforcement. Without it nothing is checked.
func (g *Gateway) SetGuard(guard *iamcheck.Guard) {
	g.guard = guard
	if g.hier != nil && guard != nil {
		g.hier.Guard = guard
	}
}

// SetHierarchy serves organizations, folders and Cloud Identity groups from
// the store, and puts projects in them: a project's parent is kept in its
// metadata, where the store looks it up.
func (g *Gateway) SetHierarchy(store *hierarchy.Store) {
	g.hier = &hierarchy.Handler{Store: store}
	store.SetProjects(projectView{g})
	if g.guard != nil {
		g.hier.Guard = g.guard
	}
}

// Mount serves an API at /<api>/, the path `stackyard gcp terraform` points
// its endpoint setting at, with the /<api> prefix removed: an API small
// enough not to need a port of its own.
func (g *Gateway) Mount(api string, h http.Handler) {
	g.mounted[api] = http.StripPrefix("/"+api, h)
}

// MountBilling serves the provider's endpoints and the unprefixed REST API.
func (g *Gateway) MountBilling(h http.Handler, unlink func(string) error) {
	// google_billing_project_info sends PUT .../billingInfo/ with a trailing
	// slash, which the proto routes don't match.
	g.billing = gcplocal.OneVersion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.URL.Path) > 1 && strings.HasSuffix(r.URL.Path, "/") {
			r.URL.Path = strings.TrimSuffix(r.URL.Path, "/")
			r.URL.RawPath = ""
		}
		h.ServeHTTP(w, r)
	}))
	g.unlinkProject = unlink
	g.Mount("cloud_billing", g.billing)
	g.Mount("billing_budgets", g.billing)
	// google_billing_project_info reaches billingInfo through its own setting.
	g.Mount("core_billing", g.billing)
}

// New returns the gateway. stateDir is where project state lives; project
// numbers are resolved against the projects found there.
func New(stateDir string) *Gateway {
	return &Gateway{stateDir: stateDir, now: time.Now, dbs: map[string]*sql.DB{}, mounted: map[string]http.Handler{}}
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
	if g.hosting != nil && g.hosting.serve(w, r) {
		return
	}
	api, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if h, ok := g.mounted[api]; ok {
		h.ServeHTTP(w, r)
		return
	}
	if strings.Contains(api, "resource_manager") && r.Method == http.MethodPost {
		if id, verb, ok := projectPolicyPath(rest); ok {
			g.serveProjectPolicy(w, r, id, verb)
			return
		}
	}
	if g.hier != nil && strings.Contains(api, "resource_manager") {
		if strings.HasSuffix(api, "3") {
			// The provider's v3 settings end in /v1/ whatever the call.
			_, after, _ := strings.Cut(rest, "/")
			rest = "v3/" + after
		}
		if g.hier.ServeResourceManager(w, r, rest) {
			return
		}
	}
	if g.hier != nil && api == "cloud_identity" && g.hier.ServeIdentity(w, r, rest) {
		return
	}
	if strings.Contains(api, "resource_manager") && g.serveProjectRequest(w, r, api, rest) {
		return
	}
	if api == "v1" && g.billing != nil && isBillingPath(rest) {
		g.billing.ServeHTTP(w, r)
		return
	}
	if g.hier != nil && versionSegment.MatchString(api) {
		// Google's own clients call the APIs without a prefix.
		if g.hier.ServeResourceManager(w, r, api+"/"+rest) || g.hier.ServeIdentity(w, r, api+"/"+rest) {
			return
		}
	}
	setting := "unknown endpoint setting"
	if api != "" && !versionSegment.MatchString(api) {
		setting = "endpoint setting " + api + "_custom_endpoint"
	}
	writeError(w, http.StatusNotImplemented, "UNIMPLEMENTED",
		fmt.Sprintf("gcp-local doesn't emulate this API: %s %s (%s).", r.Method, r.URL.Path, setting))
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
// stored, and checked only when IAM enforcement is on (SetGuard).
func (g *Gateway) serveProjectPolicy(w http.ResponseWriter, r *http.Request, idOrNumber, verb string) {
	id, ok := gcplocal.ResolveProject(g.stateDir, idOrNumber)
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
		held := req.Permissions
		if g.guard != nil {
			p, err := g.guard.Principal(r)
			if err != nil {
				e := err.(*iamcheck.Error)
				code, st := e.HTTPStatus()
				writeError(w, code, st, e.Error())
				return
			}
			held = g.guard.Holds(iamcheck.WithPrincipal(r.Context(), p), "projects/"+id, req.Permissions)
		}
		writeJSON(w, http.StatusOK, map[string]any{"permissions": held})
		return
	}
	if g.guard != nil && verb == "getIamPolicy" {
		perm := "resourcemanager.projects." + verb
		if e := g.guard.CheckHTTP(r, perm, "projects/"+id, nil); e != nil {
			code, st := e.HTTPStatus()
			writeError(w, code, st, e.Error())
			return
		}
	}

	resource := "projects/" + id
	var change *iampb.SetIamPolicyRequest
	if verb == "setIamPolicy" {
		var in iampb.Policy
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(req.Policy, &in); err != nil {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid policy JSON: "+err.Error()+".")
			return
		}
		var mask *fieldmaskpb.FieldMask
		if req.UpdateMask != "" {
			mask = &fieldmaskpb.FieldMask{Paths: strings.Split(req.UpdateMask, ",")}
		}
		change = &iampb.SetIamPolicyRequest{Resource: resource, Policy: &in, UpdateMask: mask}
		if g.guard != nil {
			r = r.WithContext(iampolicy.WithPolicyCheck(r.Context()))
			if e := g.guard.CheckPolicyHTTP(r, change); e != nil {
				code, st := e.HTTPStatus()
				writeError(w, code, st, e.Error())
				return
			}
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	db, err := g.db(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	var p *iampb.Policy
	if change == nil {
		p, err = iampolicy.Get(db, resource, nil)
	} else {
		p, err = iampolicy.SetChecked(r.Context(), db, resource, change.Policy, change.UpdateMask, nil)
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
	db, err := gcplocal.OpenProjectDB(g.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := iampolicy.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateFirebase(db); err != nil {
		db.Close()
		return nil, err
	}
	g.dbs[project] = db
	return db, nil
}

// refuseProxy answers a request sent to the gateway as an HTTP proxy.
// `stackyard gcp terraform` sets HTTPS_PROXY to the gateway, so any call that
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
	msg := fmt.Sprintf("gcp-local blocked a call to %s: local runs can only reach gcp-local", host)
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

func isBillingPath(path string) bool {
	root, _, _ := strings.Cut(path, "/")
	if root == "billingAccounts" || root == "services" {
		return true
	}
	if _, ok := billingInfoPath("v1/" + path); ok {
		return true
	}
	return root == "organizations" && strings.Contains(path, "/billingAccounts")
}

// billingInfoPath matches "<version>/projects/{id}/billingInfo".
func billingInfoPath(rest string) (string, bool) {
	parts := strings.Split(rest, "/")
	if len(parts) != 4 || !versionSegment.MatchString(parts[0]) || parts[1] != "projects" || parts[3] != "billingInfo" {
		return "", false
	}
	return parts[2], true
}

// FirebaseBillingHandler answers the paid-plan check used by firebase-tools.
func (g *Gateway) FirebaseBillingHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := billingInfoPath(strings.TrimPrefix(r.URL.Path, "/")); ok && r.Method == http.MethodGet {
			serveFirebaseBillingInfo(w, g.stateDir, id)
			return
		}
		http.NotFound(w, r)
	})
}

func serveFirebaseBillingInfo(w http.ResponseWriter, stateDir, idOrNumber string) {
	id, ok := gcplocal.ResolveProject(stateDir, idOrNumber)
	if !ok {
		writeError(w, http.StatusForbidden, "PERMISSION_DENIED",
			fmt.Sprintf("Project %q not found or permission denied.", idOrNumber))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":           "projects/" + id + "/billingInfo",
		"projectId":      id,
		"billingEnabled": true,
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
