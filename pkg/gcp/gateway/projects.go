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

	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/local"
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
	if version == "v1" && collection == "projects" && r.Method == http.MethodPost && !strings.HasSuffix(api, "3") {
		g.writeProject(w, r, "")
		return true
	}
	version, ref, ok := projectPath(path)
	if !ok {
		return false
	}
	if strings.HasSuffix(api, "3") {
		version = "v3"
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
	body := map[string]any{"name": "projects/" + p.Number, "projectId": p.ID, "displayName": p.Name, "state": p.State}
	if len(p.Labels) != 0 {
		body["labels"] = p.Labels
	}
	writeJSON(w, http.StatusOK, body)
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
	g.mu.Lock()
	defer g.mu.Unlock()
	db, err := g.projectDB(p.ID)
	if err == nil && ref == "" {
		var current projectMetadata
		var exists bool
		exists, err = loadProject(db, &current)
		if err == nil && exists && current.State == "ACTIVE" {
			writeError(w, http.StatusConflict, "ALREADY_EXISTS", "Requested entity already exists.")
			return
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
