package hierarchy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"

	"cloud.google.com/go/iam/apiv1/iampb"
	rpccode "google.golang.org/genproto/googleapis/rpc/code"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

// Guard checks callers when IAM enforcement is on; *iamcheck.Guard is one.
type Guard interface {
	Principal(r *http.Request) (iamcheck.Principal, error)
	Check(p iamcheck.Principal, permission, resource string, collections []string) *iamcheck.Error
	CheckHTTP(r *http.Request, permission, resource string, collections []string) *iamcheck.Error
	CheckSetPolicyHTTP(r *http.Request, permission string, req *iampb.SetIamPolicyRequest) *iamcheck.Error
	Holds(ctx context.Context, resource string, permissions []string) []string
}

// Handler serves the REST APIs of organizations, folders and Cloud Identity
// groups, which the gateway mounts. Guard is nil when IAM isn't enforced.
type Handler struct {
	Store *Store
	Guard Guard
}

var versionPattern = regexp.MustCompile(`^v[0-9]+$`)

// cutVerb splits "123:move" into "123" and "move".
func cutVerb(s string) (name, verb string) {
	name, verb, _ = strings.Cut(s, ":")
	return name, verb
}

// ServeResourceManager answers the Resource Manager paths for organizations,
// folders and operations ("v3/folders/123:move"), and reports false for any
// other path.
func (h *Handler) ServeResourceManager(w http.ResponseWriter, r *http.Request, rest string) bool {
	version, path, _ := strings.Cut(rest, "/")
	if !versionPattern.MatchString(version) {
		return false
	}
	head, tail, _ := strings.Cut(path, "/")
	collection, verb := cutVerb(head)
	switch {
	case collection == "organizations" && (version == "v1" || version == "v3"):
		return h.organizations(w, r, version, tail, verb)
	case collection == "folders" && (version == "v2" || version == "v3"):
		return h.folders(w, r, version, tail, verb)
	case collection == "operations" && verb == "" && tail != "" && !strings.Contains(tail, "/"):
		if r.Method != http.MethodGet {
			return false
		}
		op, e := h.Store.GetOperation("operations/" + tail)
		if e != nil {
			writeAPIError(w, e)
			return true
		}
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		w.Write(op)
		return true
	}
	return false
}

// check refuses the request, and reports true, when IAM is enforced and the
// caller lacks the permission on the resource.
func (h *Handler) check(w http.ResponseWriter, r *http.Request, permission, resource string) bool {
	if h.Guard == nil {
		return false
	}
	if e := h.Guard.CheckHTTP(r, permission, resource, nil); e != nil {
		code, st := e.HTTPStatus()
		writeJSON(w, code, apiError(code, st, e.Error()))
		return true
	}
	return false
}

// known refuses an anonymous caller, for calls with no resource to check.
func (h *Handler) known(w http.ResponseWriter, r *http.Request) bool {
	if h.Guard == nil {
		return true
	}
	p, err := h.Guard.Principal(r)
	if err == nil && p.Anonymous() {
		err = &iamcheck.Error{Unauthenticated: true}
	}
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, apiError(401, "UNAUTHENTICATED",
			"Request had invalid authentication credentials. Expected OAuth 2 access token, login cookie or other valid authentication credential."))
		return false
	}
	return true
}

// readable returns the items the caller may see, when IAM is enforced.
func (h *Handler) readable(r *http.Request, permission string, names []string) map[string]bool {
	ok := map[string]bool{}
	p, err := iamcheck.Principal{}, error(nil)
	if h.Guard != nil {
		p, err = h.Guard.Principal(r)
	}
	for _, n := range names {
		ok[n] = h.Guard == nil || (err == nil && h.Guard.Check(p, permission, n, nil) == nil)
	}
	return ok
}

// ---- Organizations ----

func (h *Handler) organizations(w http.ResponseWriter, r *http.Request, version, tail, verb string) bool {
	s := h.Store
	render := s.organizationV3
	if version == "v1" {
		render = s.organizationV1
	}
	if tail == "" {
		if verb != "search" {
			return false
		}
		var filter string
		switch {
		case version == "v1" && r.Method == http.MethodPost:
			var body struct {
				Filter string `json:"filter"`
			}
			if !decode(w, r, &body) {
				return true
			}
			filter = body.Filter
		case version == "v3" && r.Method == http.MethodGet:
			filter = r.URL.Query().Get("query")
		default:
			return false
		}
		if !h.known(w, r) {
			return true
		}
		orgs := []map[string]any{}
		if s.OrganizationName() != "" && s.matchOrganization(filter) && h.readable(r, "resourcemanager.organizations.get", []string{s.OrganizationName()})[s.OrganizationName()] {
			orgs = append(orgs, render())
		}
		writeJSON(w, http.StatusOK, map[string]any{"organizations": orgs})
		return true
	}
	id, verb := cutVerb(tail)
	if strings.Contains(id, "/") || id == "" {
		return false
	}
	name := "organizations/" + id
	switch {
	case verb == "" && r.Method == http.MethodGet:
		if h.check(w, r, "resourcemanager.organizations.get", name) {
			return true
		}
		if name != s.OrganizationName() {
			writeAPIError(w, notFound("resourcemanager.organizations.get", name))
			return true
		}
		writeJSON(w, http.StatusOK, render())
	case r.Method == http.MethodPost && (verb == "getIamPolicy" || verb == "setIamPolicy" || verb == "testIamPermissions"):
		if name != s.OrganizationName() {
			if h.check(w, r, "resourcemanager.organizations."+verb, name) {
				return true
			}
			writeAPIError(w, notFound("resourcemanager.organizations."+verb, name))
			return true
		}
		h.servePolicy(w, r, name, "organizations", verb)
	default:
		return false
	}
	return true
}

// ---- Folders ----

// folderJSON renders a folder as the API version writes it.
func folderJSON(version string, f Folder) any {
	if version == "v3" {
		return f
	}
	out := map[string]any{"name": f.Name, "parent": f.Parent, "displayName": f.DisplayName, "lifecycleState": f.State,
		"createTime": f.CreateTime, "updateTime": f.UpdateTime}
	return out
}

func folderType(version string) string {
	return "type.googleapis.com/google.cloud.resourcemanager." + version + ".Folder"
}

func (h *Handler) folders(w http.ResponseWriter, r *http.Request, version, tail, verb string) bool {
	if tail == "" {
		switch {
		case verb == "" && r.Method == http.MethodPost:
			h.createFolder(w, r, version)
		case verb == "" && r.Method == http.MethodGet:
			h.listFolders(w, r, version)
		case verb == "search" && (r.Method == http.MethodGet && version == "v3" || r.Method == http.MethodPost && version == "v2"):
			h.searchFolders(w, r, version)
		default:
			return false
		}
		return true
	}
	id, verb := cutVerb(tail)
	if strings.Contains(id, "/") || id == "" {
		return false
	}
	name := "folders/" + id
	s := h.Store
	// finish answers a change: a long-running operation in v3 (and v2's
	// move), the folder itself in the rest of v2.
	finish := func(f Folder, e *Error, operation bool) {
		if e != nil {
			writeAPIError(w, e)
			return
		}
		if !operation {
			writeJSON(w, http.StatusOK, folderJSON(version, f))
			return
		}
		op, err := s.Operation(folderType(version), folderJSON(version, f))
		if err != nil {
			writeAPIError(w, errorf(500, "INTERNAL", "%v", err))
			return
		}
		writeJSON(w, http.StatusOK, op)
	}
	switch {
	case verb == "" && r.Method == http.MethodGet:
		if h.check(w, r, "resourcemanager.folders.get", name) {
			return true
		}
		f, e := s.GetFolder(name)
		finish(f, e, false)
	case verb == "" && r.Method == http.MethodPatch:
		var in struct {
			DisplayName string `json:"displayName"`
			Etag        string `json:"etag"`
		}
		if !decode(w, r, &in) {
			return true
		}
		if mask := r.URL.Query().Get("updateMask"); mask != "" && mask != "displayName" {
			writeAPIError(w, errorf(400, "INVALID_ARGUMENT", "A folder's only changeable field is displayName: the update mask %q isn't allowed.", mask))
			return true
		}
		if h.check(w, r, "resourcemanager.folders.update", name) {
			return true
		}
		f, e := s.RenameFolder(name, in.DisplayName, in.Etag)
		finish(f, e, version == "v3")
	case verb == "" && r.Method == http.MethodDelete:
		if h.check(w, r, "resourcemanager.folders.delete", name) {
			return true
		}
		f, e := s.DeleteFolder(name)
		finish(f, e, version == "v3")
	case verb == "undelete" && r.Method == http.MethodPost:
		if h.check(w, r, "resourcemanager.folders.undelete", name) {
			return true
		}
		f, e := s.UndeleteFolder(name)
		finish(f, e, version == "v3")
	case verb == "move" && r.Method == http.MethodPost:
		var in struct {
			DestinationParent string `json:"destinationParent"`
		}
		if !decode(w, r, &in) {
			return true
		}
		if h.check(w, r, "resourcemanager.folders.move", name) || h.check(w, r, "resourcemanager.folders.move", in.DestinationParent) {
			return true
		}
		f, e := s.MoveFolder(name, in.DestinationParent)
		finish(f, e, true)
	case r.Method == http.MethodPost && (verb == "getIamPolicy" || verb == "setIamPolicy" || verb == "testIamPermissions"):
		if _, e := s.GetFolder(name); e != nil {
			if h.check(w, r, "resourcemanager.folders."+verb, name) {
				return true
			}
			writeAPIError(w, e)
			return true
		}
		h.servePolicy(w, r, name, "folders", verb)
	default:
		return false
	}
	return true
}

func (h *Handler) createFolder(w http.ResponseWriter, r *http.Request, version string) {
	var in struct {
		Parent      string `json:"parent"`
		DisplayName string `json:"displayName"`
	}
	if !decode(w, r, &in) {
		return
	}
	if version == "v2" {
		in.Parent = r.URL.Query().Get("parent")
	}
	if in.Parent == "" {
		writeAPIError(w, errorf(400, "INVALID_ARGUMENT", "A folder needs a parent: organizations/ID or folders/ID."))
		return
	}
	if h.check(w, r, "resourcemanager.folders.create", in.Parent) {
		return
	}
	f, e := h.Store.CreateFolder(in.Parent, in.DisplayName)
	if e != nil {
		writeAPIError(w, e)
		return
	}
	op, err := h.Store.Operation(folderType(version), folderJSON(version, f))
	if err != nil {
		writeAPIError(w, errorf(500, "INTERNAL", "%v", err))
		return
	}
	writeJSON(w, http.StatusOK, op)
}

func (h *Handler) listFolders(w http.ResponseWriter, r *http.Request, version string) {
	q := r.URL.Query()
	parent := q.Get("parent")
	if parent == "" {
		writeAPIError(w, errorf(400, "INVALID_ARGUMENT", "Listing folders needs a parent: organizations/ID or folders/ID."))
		return
	}
	if h.check(w, r, "resourcemanager.folders.list", parent) {
		return
	}
	folders, e := h.Store.ListFolders(parent, q.Get("showDeleted") == "true")
	h.writeFolders(w, version, folders, e)
}

func (h *Handler) searchFolders(w http.ResponseWriter, r *http.Request, version string) {
	var query string
	if version == "v2" {
		var in struct {
			Query string `json:"query"`
		}
		if !decode(w, r, &in) {
			return
		}
		query = in.Query
	} else {
		query = r.URL.Query().Get("query")
	}
	if !h.known(w, r) {
		return
	}
	folders, e := h.Store.SearchFolders(query)
	if e == nil && h.Guard != nil {
		names := make([]string, len(folders))
		for i, f := range folders {
			names[i] = f.Name
		}
		seen := h.readable(r, "resourcemanager.folders.get", names)
		kept := folders[:0]
		for _, f := range folders {
			if seen[f.Name] {
				kept = append(kept, f)
			}
		}
		folders = kept
	}
	h.writeFolders(w, version, folders, e)
}

func (h *Handler) writeFolders(w http.ResponseWriter, version string, folders []Folder, e *Error) {
	if e != nil {
		writeAPIError(w, e)
		return
	}
	out := make([]any, len(folders))
	for i, f := range folders {
		out[i] = folderJSON(version, f)
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": out})
}

// ---- IAM policies of folders and the organization ----

// servePolicy answers getIamPolicy, setIamPolicy and testIamPermissions on a
// folder or the organization, which exists.
func (h *Handler) servePolicy(w http.ResponseWriter, r *http.Request, resource, kind, verb string) {
	var req struct {
		Policy      json.RawMessage `json:"policy"`
		UpdateMask  string          `json:"updateMask"`
		Permissions []string        `json:"permissions"`
	}
	if !decode(w, r, &req) {
		return
	}
	perm := "resourcemanager." + kind + "." + verb
	if verb == "testIamPermissions" {
		held := req.Permissions
		if h.Guard != nil {
			p, err := h.Guard.Principal(r)
			if err != nil {
				e := err.(*iamcheck.Error)
				code, st := e.HTTPStatus()
				writeJSON(w, code, apiError(code, st, e.Error()))
				return
			}
			held = h.Guard.Holds(iamcheck.WithPrincipal(r.Context(), p), resource, req.Permissions)
		}
		writeJSON(w, http.StatusOK, map[string]any{"permissions": held})
		return
	}
	var change *iampb.SetIamPolicyRequest
	if verb == "setIamPolicy" {
		var in iampb.Policy
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(req.Policy, &in); err != nil {
			writeAPIError(w, errorf(400, "INVALID_ARGUMENT", "Invalid policy JSON: %v.", err))
			return
		}
		var mask *fieldmaskpb.FieldMask
		if req.UpdateMask != "" {
			mask = &fieldmaskpb.FieldMask{Paths: strings.Split(req.UpdateMask, ",")}
		}
		change = &iampb.SetIamPolicyRequest{Resource: resource, Policy: &in, UpdateMask: mask}
		if h.Guard != nil {
			r = r.WithContext(iampolicy.WithPolicyCheck(r.Context()))
			if e := h.Guard.CheckSetPolicyHTTP(r, perm, change); e != nil {
				code, st := e.HTTPStatus()
				writeJSON(w, code, apiError(code, st, e.Error()))
				return
			}
		}
	} else if h.check(w, r, perm, resource) {
		return
	}
	db, err := h.Store.DB()
	var p *iampb.Policy
	if err == nil {
		if change == nil {
			p, err = iampolicy.Get(db, resource, nil)
		} else {
			p, err = iampolicy.SetChecked(r.Context(), db, resource, change.Policy, change.UpdateMask, nil)
		}
	}
	if err != nil {
		st := status.Convert(err)
		code := map[codes.Code]int{codes.InvalidArgument: 400, codes.Aborted: 409}[st.Code()]
		if code == 0 {
			code = http.StatusInternalServerError
		}
		writeAPIError(w, &Error{code, rpccode.Code(st.Code()).String(), st.Message()})
		return
	}
	out, err := protojson.Marshal(p)
	if err != nil {
		writeAPIError(w, errorf(500, "INTERNAL", "%v", err))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.Write(out)
}

// Exists reports whether a folder (in any state) or the organization exists:
// the IAM service asks before attaching a deny policy.
func (s *Store) Exists(name string) bool {
	if name == s.OrganizationName() {
		return name != ""
	}
	if !strings.HasPrefix(name, "folders/") {
		return false
	}
	_, e := s.GetFolder(name)
	return e == nil
}

// ---- JSON ----

func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeAPIError(w, errorf(400, "INVALID_ARGUMENT", "Couldn't read the request body."))
		return false
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return true
	}
	if err := json.Unmarshal(data, into); err != nil {
		writeAPIError(w, errorf(400, "INVALID_ARGUMENT", "Invalid JSON body: %v.", err))
		return false
	}
	return true
}

func apiError(code int, status, msg string) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": msg, "status": status}}
}

func writeAPIError(w http.ResponseWriter, e *Error) {
	writeJSON(w, e.Code, apiError(e.Code, e.Status, e.Message))
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(body)
}
