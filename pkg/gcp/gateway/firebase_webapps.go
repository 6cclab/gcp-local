package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// webApp is a Firebase Web App (firebase.projects.webApps, v1beta1).
type webApp struct {
	Name        string   `json:"name"`
	AppID       string   `json:"appId"`
	DisplayName string   `json:"displayName,omitempty"`
	ProjectID   string   `json:"projectId"`
	AppURLs     []string `json:"appUrls,omitempty"`
	WebID       string   `json:"webId"`
	APIKeyID    string   `json:"apiKeyId,omitempty"`
	State       string   `json:"state"`
	Etag        string   `json:"etag"`
	ExpireTime  string   `json:"expireTime,omitempty"`
}

const webAppPrefix = "webApps/"

// webApps serves projects/P/webApps: create, list, get, patch, remove, undelete
// and the app's config. Every change finishes at once, so its operation comes
// back done. An app made without an apiKeyId gets a made-up one: no key is
// created in the API Keys service.
func (g *Gateway) webApps(w http.ResponseWriter, r *http.Request, projectRef string, rest []string) {
	project, ok := g.firebaseProject(w, projectRef)
	if !ok {
		return
	}
	var id, verb, sub string
	if len(rest) > 0 {
		// App IDs have colons (1:NUMBER:web:HEX), so only a known verb at the end is one.
		id = rest[0]
		for _, v := range []string{"remove", "undelete"} {
			if trimmed, ok := strings.CutSuffix(id, ":"+v); ok {
				id, verb = trimmed, v
			}
		}
	}
	if len(rest) == 2 {
		sub = rest[1]
	}
	if len(rest) > 2 || (sub != "" && sub != "config") {
		http.NotFound(w, r)
		return
	}
	permission := map[string]string{
		"": "get", "remove": "delete", "undelete": "undelete",
	}[verb]
	switch {
	case id == "" && r.Method == http.MethodPost:
		permission = "create"
	case id == "" && r.Method == http.MethodGet:
		permission = "list"
	case r.Method == http.MethodPatch:
		permission = "update"
	}
	if !g.firebaseAllowed(w, r, project, "firebase.clients."+permission) {
		return
	}
	db, err := g.firebaseDB(project)
	if err != nil {
		firebaseResult(w, nil, err)
		return
	}
	switch {
	case id == "" && r.Method == http.MethodGet:
		items, err := firebaseList(db, webAppPrefix, true)
		out := map[string]any{}
		var apps []json.RawMessage
		for _, item := range items {
			var a webApp
			if json.Unmarshal(item, &a) == nil && (a.State == "ACTIVE" || r.URL.Query().Get("showDeleted") == "true") {
				apps = append(apps, item)
			}
		}
		if len(apps) > 0 {
			out["apps"] = apps
		}
		firebaseResult(w, out, err)
	case id == "" && r.Method == http.MethodPost:
		var in webApp
		if !firebaseBody(w, r, &in) {
			return
		}
		number := gcplocal.ProjectNumber(project)
		hexID := randomHex(8)
		a := webApp{
			AppID: "1:" + number + ":web:" + hexID, DisplayName: in.DisplayName, ProjectID: project,
			WebID: randomHex(16), APIKeyID: in.APIKeyID, State: "ACTIVE", Etag: randomHex(8),
		}
		if a.APIKeyID == "" {
			a.APIKeyID = newUUID()
		}
		a.Name = "projects/" + project + "/webApps/" + a.AppID
		if r.URL.Query().Get("validateOnly") != "true" {
			if err := firebaseSet(db, webAppPrefix+a.AppID, a); err != nil {
				firebaseResult(w, nil, err)
				return
			}
		}
		writeJSON(w, 200, webAppOperation(a))
	case id != "" && sub == "config" && r.Method == http.MethodGet:
		a, ok := readWebApp(w, db, id)
		if !ok {
			return
		}
		writeJSON(w, 200, map[string]any{
			"projectId": project, "appId": a.AppID, "apiKey": webAppKey(a.AppID),
			"authDomain": project + ".firebaseapp.com", "storageBucket": project + ".firebasestorage.app",
			"messagingSenderId": gcplocal.ProjectNumber(project),
		})
	case id != "" && verb == "" && r.Method == http.MethodGet:
		a, ok := readWebApp(w, db, id)
		if ok {
			writeJSON(w, 200, a)
		}
	case id != "" && verb == "" && r.Method == http.MethodPatch:
		a, ok := readWebApp(w, db, id)
		if !ok {
			return
		}
		var in webApp
		if !firebaseBody(w, r, &in) {
			return
		}
		mask := r.URL.Query().Get("updateMask")
		if mask == "" {
			mask = "displayName,apiKeyId"
		}
		for _, field := range strings.Split(mask, ",") {
			switch strings.TrimSpace(field) {
			case "displayName", "display_name":
				a.DisplayName = in.DisplayName
			case "apiKeyId", "api_key_id":
				a.APIKeyID = in.APIKeyID
			default:
				writeError(w, 400, "INVALID_ARGUMENT", "Field "+field+" can't be updated.")
				return
			}
		}
		a.Etag = randomHex(8)
		if err := firebaseSet(db, webAppPrefix+id, a); err != nil {
			firebaseResult(w, nil, err)
			return
		}
		writeJSON(w, 200, a)
	case id != "" && (verb == "remove" || verb == "undelete") && r.Method == http.MethodPost:
		var in struct {
			Immediate    bool `json:"immediate"`
			AllowMissing bool `json:"allowMissing"`
			ValidateOnly bool `json:"validateOnly"`
		}
		if !firebaseBody(w, r, &in) {
			return
		}
		body, err := firebaseGet(db, webAppPrefix+id)
		if errors.Is(err, sql.ErrNoRows) && verb == "remove" && in.AllowMissing {
			writeJSON(w, 200, map[string]any{"name": "operations/remove-" + randomHex(8), "done": true, "response": map[string]any{}})
			return
		}
		a, ok := decodeWebApp(w, body, err)
		if !ok {
			return
		}
		if verb == "remove" && a.State == "DELETED" || verb == "undelete" && a.State != "DELETED" {
			writeError(w, 400, "FAILED_PRECONDITION", "The app is "+strings.ToLower(a.State)+".")
			return
		}
		if in.ValidateOnly {
			writeJSON(w, 200, webAppOperation(a))
			return
		}
		switch {
		case verb == "undelete":
			a.State, a.ExpireTime = "ACTIVE", ""
			err = firebaseSet(db, webAppPrefix+id, a)
		case in.Immediate:
			a.State = "DELETED"
			_, err = db.Exec("DELETE FROM firebase_resources WHERE name = ?", webAppPrefix+id)
		default:
			a.State, a.ExpireTime = "DELETED", g.now().UTC().AddDate(0, 0, 30).Format("2006-01-02T15:04:05Z")
			err = firebaseSet(db, webAppPrefix+id, a)
		}
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		writeJSON(w, 200, webAppOperation(a))
	default:
		http.NotFound(w, r)
	}
}

func readWebApp(w http.ResponseWriter, db *sql.DB, id string) (webApp, bool) {
	body, err := firebaseGet(db, webAppPrefix+id)
	a, ok := decodeWebApp(w, body, err)
	if ok && a.State != "ACTIVE" {
		writeError(w, 404, "NOT_FOUND", "Requested entity was not found.")
		return a, false
	}
	return a, ok
}

func decodeWebApp(w http.ResponseWriter, body []byte, err error) (webApp, bool) {
	var a webApp
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, 404, "NOT_FOUND", "Requested entity was not found.")
		return a, false
	}
	if err == nil {
		err = json.Unmarshal(body, &a)
	}
	if err != nil {
		writeError(w, 500, "INTERNAL", err.Error())
		return a, false
	}
	return a, true
}

func webAppOperation(a webApp) map[string]any {
	response := map[string]any{"@type": "type.googleapis.com/google.firebase.service.v1beta1.WebApp"}
	raw, _ := json.Marshal(a)
	json.Unmarshal(raw, &response)
	return map[string]any{"name": "operations/workflows/" + randomHex(12), "done": true, "response": response}
}

// webAppKey is the app's browser key in its config: shaped like Google's, and
// the same on every read.
func webAppKey(appID string) string {
	sum := sha256.Sum256([]byte(appID))
	return "AIza" + hex.EncodeToString(sum[:])[:35]
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func newUUID() string {
	h := randomHex(16)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
