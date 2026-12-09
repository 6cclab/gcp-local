package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/local"
)

func migrateFirebase(db *sql.DB) error {
	return local.Migrate(db, "firebase_gateway", []string{`
		CREATE TABLE IF NOT EXISTS firebase_resources (name TEXT PRIMARY KEY, body BLOB NOT NULL);
		CREATE TABLE IF NOT EXISTS firebase_hosting_blobs (hash TEXT PRIMARY KEY, body BLOB NOT NULL);
	`})
}

func (g *Gateway) firebaseDB(project string) (*sql.DB, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.db(project)
}

func firebaseGet(db *sql.DB, name string) (json.RawMessage, error) {
	var data []byte
	err := db.QueryRow("SELECT body FROM firebase_resources WHERE name = ?", name).Scan(&data)
	return data, err
}

func firebaseSet(db *sql.DB, name string, data any) error {
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = db.Exec("INSERT INTO firebase_resources(name, body) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET body = excluded.body", name, body)
	return err
}

func firebaseList(db *sql.DB, prefix string, direct bool) ([]json.RawMessage, error) {
	rows, err := db.Query("SELECT name, body FROM firebase_resources WHERE instr(name, ?) = 1 ORDER BY name", prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []json.RawMessage{}
	for rows.Next() {
		var name string
		var body []byte
		if err := rows.Scan(&name, &body); err != nil {
			return nil, err
		}
		if !direct || !strings.Contains(strings.TrimPrefix(name, prefix), "/") {
			items = append(items, body)
		}
	}
	return items, rows.Err()
}

func firebaseResult(w http.ResponseWriter, data any, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeError(w, 404, "NOT_FOUND", "Resource not found.")
	case err != nil:
		writeError(w, 500, "INTERNAL", err.Error())
	default:
		writeJSON(w, 200, data)
	}
}

func firebaseBody(w http.ResponseWriter, r *http.Request, data any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	if err := json.NewDecoder(r.Body).Decode(data); err != nil {
		writeError(w, 400, "INVALID_ARGUMENT", "Invalid JSON request.")
		return false
	}
	return true
}

func (g *Gateway) firebaseAllowed(w http.ResponseWriter, r *http.Request, project, permission string) bool {
	return iamcheck.AllowFirebaseHTTP(g.guard, w, r, project, permission)
}

func (g *Gateway) firebaseProject(w http.ResponseWriter, id string) (string, bool) {
	project, ok := gcplocal.ResolveProject(g.stateDir, id)
	if !ok {
		writeError(w, 404, "NOT_FOUND", "Project not found.")
	}
	return project, ok
}

func firebaseVerb(r *http.Request, listing bool) string {
	switch r.Method {
	case http.MethodGet:
		if listing {
			return "list"
		}
		return "get"
	case http.MethodPost:
		return "create"
	case http.MethodPatch, http.MethodPut:
		return "update"
	case http.MethodDelete:
		return "delete"
	}
	return ""
}

func (g *Gateway) FirebaseStorageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(p) != 4 || p[0] != "v1alpha" || p[1] != "projects" || p[3] != "defaultBucket" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if project, ok := g.firebaseProject(w, p[2]); ok && g.firebaseAllowed(w, r, project, "firebasestorage.defaultBucket.get") {
			writeJSON(w, 200, map[string]any{"bucket": map[string]string{"name": "projects/" + project + "/buckets/" + project + ".firebasestorage.app"}})
		}
	})
}
