package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/local"
)

// Explicitly managed projects have metadata in their project database.
// Implicit projects keep the same defaults as before.
type projectMetadata struct {
	ID     string            `json:"projectId"`
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels,omitempty"`
	Parent json.RawMessage   `json:"parent,omitempty"`
	Tags   map[string]string `json:"tags,omitempty"`
	State  string            `json:"lifecycleState"`
	Number string            `json:"projectNumber"`
}

func (g *Gateway) serveProjectRequest(w http.ResponseWriter, r *http.Request, api, path string) bool {
	version, collection, _ := strings.Cut(path, "/")
	if strings.HasSuffix(api, "3") {
		version = "v3"
	}
	switch {
	case collection == "projects" && version == "v1" && r.Method == http.MethodPost:
		g.writeProject(w, r, "")
		return true
	case collection == "projects" && version == "v3" && r.Method == http.MethodPost:
		g.createProjectV3(w, r)
		return true
	case collection == "projects" && r.Method == http.MethodGet && (version == "v1" || version == "v3"):
		g.searchProjects(w, r, version, r.URL.Query().Get("filter"), r.URL.Query().Get("parent"))
		return true
	case collection == "projects:search" && version == "v3" && r.Method == http.MethodGet:
		g.searchProjects(w, r, version, r.URL.Query().Get("query"), "")
		return true
	}
	_, ref, ok := projectPath(path)
	if !ok {
		return false
	}
	ref, verb, _ := strings.Cut(ref, ":")
	switch {
	case verb == "move" && version == "v3" && r.Method == http.MethodPost:
		g.moveProject(w, r, ref)
		return true
	case verb == "getAncestry" && version == "v1" && r.Method == http.MethodPost:
		g.getAncestry(w, r, ref)
		return true
	case verb != "":
		return false
	}
	switch r.Method {
	case http.MethodGet:
		g.readProject(w, version, ref)
	case http.MethodPut:
		if version != "v1" {
			return false
		}
		g.writeProject(w, r, ref)
	case http.MethodDelete:
		if version != "v1" {
			return false
		}
		g.deleteProject(w, ref)
	default:
		return false
	}
	return true
}

func (g *Gateway) projectDB(id string) (*sql.DB, error) {
	db, err := g.db(id)
	if err != nil {
		return nil, err
	}
	err = local.Migrate(db, "resourcemanager", []string{`CREATE TABLE project_metadata (
		id INTEGER PRIMARY KEY CHECK (id = 1), spec BLOB NOT NULL
	);`})
	return db, err
}

func loadProject(db *sql.DB, p *projectMetadata) (bool, error) {
	var data []byte
	err := db.QueryRow(`SELECT spec FROM project_metadata WHERE id = 1`).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(data, p)
}

func storeProject(db *sql.DB, p projectMetadata) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO project_metadata(id, spec) VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET spec = excluded.spec`, data)
	return err
}

func (g *Gateway) readProject(w http.ResponseWriter, version, ref string) {
	id, ok := gcplocal.ResolveProject(g.stateDir, ref)
	if !ok {
		writeError(w, http.StatusForbidden, "PERMISSION_DENIED", fmt.Sprintf("Project %q not found or permission denied.", ref))
		return
	}
	p := projectMetadata{ID: id, Name: id, Number: gcplocal.ProjectNumber(id), State: "ACTIVE"}
	g.mu.Lock()
	_, err := os.Stat(gcplocal.ProjectDir(g.stateDir, id))
	if err == nil {
		var db *sql.DB
		db, err = g.projectDB(id)
		if err == nil {
			_, err = loadProject(db, &p)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	g.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	p.Number = gcplocal.ProjectNumber(id)
	if version != "v3" {
		writeJSON(w, http.StatusOK, p)
		return
	}
	writeJSON(w, http.StatusOK, projectV3(p))
}

// projectV3 is a project as Resource Manager v3 writes it.
func projectV3(p projectMetadata) map[string]any {
	body := map[string]any{"name": "projects/" + p.Number, "projectId": p.ID, "displayName": p.Name, "state": p.State}
	if len(p.Labels) != 0 {
		body["labels"] = p.Labels
	}
	if parent := parentName(p.Parent); parent != "" {
		body["parent"] = parent
	}
	return body
}

// parentName turns a stored v1 parent ({"type":"folder","id":"1"}) into
// "folders/1", "organizations/2", or "" when there is none.
func parentName(raw json.RawMessage) string {
	var v struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil || v.ID == "" {
		return ""
	}
	switch strings.ToLower(v.Type) {
	case "folder":
		return "folders/" + v.ID
	case "organization":
		return "organizations/" + v.ID
	}
	return ""
}

// parentRaw is the stored v1 form of a parent such as "folders/1".
func parentRaw(name string) json.RawMessage {
	kind, id, _ := strings.Cut(name, "/")
	data, _ := json.Marshal(map[string]string{"type": strings.TrimSuffix(kind, "s"), "id": id})
	return data
}

func (g *Gateway) writeProject(w http.ResponseWriter, r *http.Request, ref string) {
	var p projectMetadata
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&p); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Request contains an invalid argument.")
		return
	}
	if ref != "" {
		id, ok := gcplocal.ResolveProject(g.stateDir, ref)
		if !ok {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "Project not found.")
			return
		}
		p.ID = id
	}
	if gcplocal.ValidateProjectID(p.ID) != nil || p.Name == "" {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Request contains an invalid argument.")
		return
	}
	p.Number, p.State = gcplocal.ProjectNumber(p.ID), "ACTIVE"
	if ref == "" && len(p.Parent) != 0 {
		parent := parentName(p.Parent)
		if parent == "" {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", `The parent must be {"type": "organization" or "folder", "id": "ID"}.`)
			return
		}
		if !g.allowParent(w, r, "resourcemanager.projects.create", parent) {
			return
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	db, err := g.projectDB(p.ID)
	if err == nil {
		var current projectMetadata
		var exists bool
		exists, err = loadProject(db, &current)
		if err == nil && ref == "" && exists && current.State == "ACTIVE" {
			writeError(w, http.StatusConflict, "ALREADY_EXISTS", "Requested entity already exists.")
			return
		}
		// An update that doesn't mention the parent keeps it; only a move
		// changes it.
		if err == nil && ref != "" && exists {
			if len(p.Parent) == 0 {
				p.Parent = current.Parent
			} else if parentName(p.Parent) != parentName(current.Parent) {
				writeError(w, http.StatusBadRequest, "FAILED_PRECONDITION", "A project's parent can't be changed by an update: move the project (projects.move) instead.")
				return
			}
		}
	}
	if err == nil {
		err = storeProject(db, p)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	if ref != "" {
		writeJSON(w, http.StatusOK, p)
		return
	}
	fields := struct {
		Type string `json:"@type"`
		projectMetadata
	}{"type.googleapis.com/google.cloudresourcemanager.v1.Project", p}
	writeJSON(w, http.StatusOK, map[string]any{"name": "operations/create-" + p.ID, "done": true, "response": fields})
}

func (g *Gateway) deleteProject(w http.ResponseWriter, ref string) {
	id, ok := gcplocal.ResolveProject(g.stateDir, ref)
	if !ok {
		writeError(w, http.StatusNotFound, "NOT_FOUND", "Project not found.")
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	p := projectMetadata{ID: id, Name: id, Number: gcplocal.ProjectNumber(id)}
	db, err := g.projectDB(id)
	if err == nil {
		_, err = loadProject(db, &p)
	}
	if err == nil && g.unlinkProject != nil {
		err = g.unlinkProject(id)
	}
	if err == nil {
		p.State = "DELETE_REQUESTED"
		err = storeProject(db, p)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// allowParent checks that a project can be put under parent, and that the
// caller may do it (permission on the parent) when IAM is enforced. It writes
// the refusal and returns false otherwise. It never runs under g.mu.
func (g *Gateway) allowParent(w http.ResponseWriter, r *http.Request, permission, parent string) bool {
	if g.guard != nil {
		if e := g.guard.CheckHTTP(r, permission, parent, nil); e != nil {
			code, st := e.HTTPStatus()
			writeError(w, code, st, e.Error())
			return false
		}
	}
	if g.hier != nil {
		if e := g.hier.Store.CheckParent(parent); e != nil {
			writeError(w, e.Code, e.Status, e.Message)
			return false
		}
	}
	return true
}

// operation returns a finished long-running operation for a project call.
func (g *Gateway) operation(typeURL string, p projectMetadata, v3 bool) (map[string]any, error) {
	var body any = p
	if v3 {
		body = projectV3(p)
	}
	if g.hier != nil {
		return g.hier.Store.Operation(typeURL, body)
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	res := map[string]any{}
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, err
	}
	res["@type"] = typeURL
	return map[string]any{"name": "operations/create-" + p.ID, "done": true, "response": res}, nil
}

const projectTypeV3 = "type.googleapis.com/google.cloud.resourcemanager.v3.Project"

// createProjectV3 serves projects.create of Resource Manager v3.
func (g *Gateway) createProjectV3(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ProjectID   string            `json:"projectId"`
		DisplayName string            `json:"displayName"`
		Parent      string            `json:"parent"`
		Labels      map[string]string `json:"labels"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Request contains an invalid argument.")
		return
	}
	if in.DisplayName == "" {
		in.DisplayName = in.ProjectID
	}
	p := projectMetadata{ID: in.ProjectID, Name: in.DisplayName, Labels: in.Labels, State: "ACTIVE", Number: gcplocal.ProjectNumber(in.ProjectID)}
	if gcplocal.ValidateProjectID(p.ID) != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Request contains an invalid argument.")
		return
	}
	if in.Parent != "" {
		if !strings.HasPrefix(in.Parent, "folders/") && !strings.HasPrefix(in.Parent, "organizations/") {
			writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", `The parent must be "folders/ID" or "organizations/ID".`)
			return
		}
		if !g.allowParent(w, r, "resourcemanager.projects.create", in.Parent) {
			return
		}
		p.Parent = parentRaw(in.Parent)
	}
	g.mu.Lock()
	db, err := g.projectDB(p.ID)
	if err == nil {
		var current projectMetadata
		var exists bool
		exists, err = loadProject(db, &current)
		if err == nil && exists && current.State == "ACTIVE" {
			g.mu.Unlock()
			writeError(w, http.StatusConflict, "ALREADY_EXISTS", "Requested entity already exists.")
			return
		}
	}
	if err == nil {
		err = storeProject(db, p)
	}
	g.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	op, err := g.operation(projectTypeV3, p, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, op)
}

// loadOrDefault reads a project's metadata, or the defaults of one that
// only exists implicitly. Callers hold g.mu.
func (g *Gateway) loadOrDefault(id string) (projectMetadata, *sql.DB, error) {
	p := projectMetadata{ID: id, Name: id, Number: gcplocal.ProjectNumber(id), State: "ACTIVE"}
	db, err := g.projectDB(id)
	if err == nil {
		_, err = loadProject(db, &p)
	}
	p.Number = gcplocal.ProjectNumber(id)
	return p, db, err
}

// moveProject serves projects.move: the project goes under another folder
// or organization.
func (g *Gateway) moveProject(w http.ResponseWriter, r *http.Request, ref string) {
	var in struct {
		DestinationParent string `json:"destinationParent"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Request contains an invalid argument.")
		return
	}
	id, ok := gcplocal.ResolveProject(g.stateDir, ref)
	if !ok {
		writeError(w, http.StatusForbidden, "PERMISSION_DENIED", fmt.Sprintf("Project %q not found or permission denied.", ref))
		return
	}
	if !strings.HasPrefix(in.DestinationParent, "folders/") && !strings.HasPrefix(in.DestinationParent, "organizations/") {
		writeError(w, http.StatusBadRequest, "INVALID_ARGUMENT", `The destination parent must be "folders/ID" or "organizations/ID".`)
		return
	}
	if g.guard != nil {
		if e := g.guard.CheckHTTP(r, "resourcemanager.projects.move", "projects/"+id, nil); e != nil {
			code, st := e.HTTPStatus()
			writeError(w, code, st, e.Error())
			return
		}
	}
	if !g.allowParent(w, r, "resourcemanager.projects.create", in.DestinationParent) {
		return
	}
	g.mu.Lock()
	p, db, err := g.loadOrDefault(id)
	if err == nil && p.State != "ACTIVE" {
		g.mu.Unlock()
		writeError(w, http.StatusBadRequest, "FAILED_PRECONDITION", fmt.Sprintf("Project %s is %s: only an active project can be moved.", id, p.State))
		return
	}
	if err == nil {
		p.Parent = parentRaw(in.DestinationParent)
		err = storeProject(db, p)
	}
	g.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	op, err := g.operation(projectTypeV3, p, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, op)
}

// getAncestry serves projects.getAncestry of v1: the project, then the
// folders and the organization above it.
func (g *Gateway) getAncestry(w http.ResponseWriter, r *http.Request, ref string) {
	id, ok := gcplocal.ResolveProject(g.stateDir, ref)
	if !ok {
		writeError(w, http.StatusForbidden, "PERMISSION_DENIED", fmt.Sprintf("Project %q not found or permission denied.", ref))
		return
	}
	if g.guard != nil {
		if e := g.guard.CheckHTTP(r, "resourcemanager.projects.get", "projects/"+id, nil); e != nil {
			code, st := e.HTTPStatus()
			writeError(w, code, st, e.Error())
			return
		}
	}
	chain := []map[string]any{{"resourceId": map[string]string{"type": "project", "id": id}}}
	if g.hier != nil {
		for _, name := range g.hier.Store.Ancestors("projects/" + id) {
			kind, rid, _ := strings.Cut(name, "/")
			chain = append(chain, map[string]any{"resourceId": map[string]string{"type": strings.TrimSuffix(kind, "s"), "id": rid}})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ancestor": chain})
}

// searchProjects serves projects.list of v1 (filter), and projects.list and
// projects.search of v3 (parent, query). Terms are separated by spaces and
// all must match: parent:folders/1, parent.type:folder, parent.id:1, id:x,
// name:x, state:ACTIVE, labels.k:v, or a bare word, which matches the ID or
// name. Without a state term only active projects match.
func (g *Gateway) searchProjects(w http.ResponseWriter, r *http.Request, version, query, parent string) {
	var principal *iamcheck.Principal
	if g.guard != nil {
		p, err := g.guard.Principal(r)
		if err == nil && p.Anonymous() {
			err = &iamcheck.Error{Unauthenticated: true}
		}
		if err != nil {
			writeError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Request had invalid authentication credentials.")
			return
		}
		principal = &p
	}
	if parent != "" {
		query += " parent:" + parent
	}
	g.mu.Lock()
	projects, err := g.allProjects()
	g.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	out := []any{}
	for _, p := range projects {
		if !matchProject(p, query) || (principal != nil && g.guard.Check(*principal, "resourcemanager.projects.get", "projects/"+p.ID, nil) != nil) {
			continue
		}
		if version == "v3" {
			out = append(out, projectV3(p))
		} else {
			out = append(out, p)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": out})
}

// allProjects returns every project that has state, with its metadata (or
// the defaults), by ID. Callers hold g.mu.
func (g *Gateway) allProjects() ([]projectMetadata, error) {
	ids, err := gcplocal.ListProjects(g.stateDir)
	if err != nil {
		return nil, err
	}
	var out []projectMetadata
	for _, id := range ids {
		p, _, err := g.loadOrDefault(id)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// matchProject reports whether a project satisfies a search query.
func matchProject(p projectMetadata, query string) bool {
	parent := parentName(p.Parent)
	stateGiven := false
	for _, term := range strings.Fields(query) {
		if strings.EqualFold(term, "AND") {
			continue
		}
		key, value, ok := strings.Cut(term, ":")
		if !ok {
			key, value = "", term
		}
		value = strings.Trim(value, `"'`)
		var match bool
		switch strings.ToLower(key) {
		case "parent":
			match = parent == value
		case "parent.type":
			match = strings.HasPrefix(parent, strings.ToLower(value)+"s/")
		case "parent.id":
			_, id, _ := strings.Cut(parent, "/")
			match = id != "" && id == value
		case "id", "projectid":
			match = strings.EqualFold(p.ID, value)
		case "name", "displayname":
			match = strings.Contains(strings.ToLower(p.Name), strings.ToLower(value))
		case "state", "lifecyclestate":
			stateGiven = true
			match = strings.EqualFold(p.State, value)
		case "":
			match = strings.Contains(p.ID, strings.ToLower(value)) || strings.Contains(strings.ToLower(p.Name), strings.ToLower(value))
		default:
			if label, ok := strings.CutPrefix(strings.ToLower(key), "labels."); ok {
				for k, v := range p.Labels {
					if strings.ToLower(k) == label && (value == "*" || v == value) {
						match = true
					}
				}
			}
		}
		if !match {
			return false
		}
	}
	return stateGiven || p.State == "ACTIVE"
}

// projectView tells the hierarchy where projects sit. Callers of its methods
// never hold g.mu, and nothing holding g.mu calls the hierarchy.
type projectView struct{ g *Gateway }

func (v projectView) Parent(project string) string {
	g := v.g
	if gcplocal.ValidateProjectID(project) != nil {
		return ""
	}
	if _, err := os.Stat(gcplocal.ProjectDir(g.stateDir, project)); err != nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	p, _, err := g.loadOrDefault(project)
	if err != nil {
		return ""
	}
	return parentName(p.Parent)
}

func (v projectView) Under(parent string) []string {
	g := v.g
	g.mu.Lock()
	defer g.mu.Unlock()
	projects, err := g.allProjects()
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range projects {
		if p.State == "ACTIVE" && parentName(p.Parent) == parent {
			out = append(out, p.ID)
		}
	}
	return out
}
