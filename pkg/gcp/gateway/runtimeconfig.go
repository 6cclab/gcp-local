package gateway

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

const runtimeConfigPrefix = "runtimeconfig/configs/"

type configValue struct {
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Text        *string `json:"text,omitempty"`
	Value       *string `json:"value,omitempty"`
	UpdateTime  string  `json:"updateTime,omitempty"`
}

func (g *Gateway) RuntimeConfigHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.SplitN(strings.Trim(r.URL.Path, "/"), "/", 7)
		if len(p) < 4 || p[0] != "v1beta1" || p[1] != "projects" || p[3] != "configs" || (len(p) >= 6 && p[5] != "variables") {
			http.NotFound(w, r)
			return
		}
		project, ok := g.firebaseProject(w, p[2])
		if !ok {
			return
		}
		kind := "configs"
		prefix := runtimeConfigPrefix
		name := "projects/" + p[2] + "/configs"
		if len(p) >= 6 {
			kind = "variables"
			prefix += p[4] + "/variables/"
			name += "/" + p[4] + "/variables"
		}
		list := len(p) == 4 || len(p) == 6
		key := prefix
		if !list {
			key += p[len(p)-1]
			name += "/" + p[len(p)-1]
		}
		verb := firebaseVerb(r, list)
		if verb == "" || !g.firebaseAllowed(w, r, project, "runtimeconfig."+kind+"."+verb) {
			return
		}
		db, err := g.firebaseDB(project)
		if err != nil {
			firebaseResult(w, nil, err)
			return
		}
		if kind == "variables" {
			if _, err := firebaseGet(db, runtimeConfigPrefix+p[4]); err != nil {
				firebaseResult(w, nil, err)
				return
			}
		}
		switch {
		case r.Method == http.MethodGet && list:
			items, err := firebaseList(db, prefix, kind == "configs")
			firebaseResult(w, map[string]any{kind: items}, err)
		case r.Method == http.MethodGet && !list:
			out, err := firebaseGet(db, key)
			firebaseResult(w, out, err)
		case r.Method == http.MethodPost && list, r.Method == http.MethodPut && !list:
			var item configValue
			if !firebaseBody(w, r, &item) {
				return
			}
			item.Name = strings.TrimPrefix(item.Name, "/")
			if kind == "variables" {
				if item.Text != nil && item.Value != nil {
					writeError(w, 400, "INVALID_ARGUMENT", "Specify text or value for a variable.")
					return
				}
				if item.Value != nil {
					if _, err := base64.StdEncoding.DecodeString(*item.Value); err != nil {
						writeError(w, 400, "INVALID_ARGUMENT", "Variable value must be base64.")
						return
					}
				}
				item.UpdateTime = g.now().UTC().Format(time.RFC3339Nano)
			}
			if list {
				id, valid := strings.CutPrefix(item.Name, name+"/")
				if !valid || id == "" || (kind == "configs" && strings.Contains(id, "/")) {
					writeError(w, 400, "INVALID_ARGUMENT", "Invalid Runtime Config resource name.")
					return
				}
				key += id
				body, _ := json.Marshal(item)
				configKey := ""
				if kind == "variables" {
					configKey = runtimeConfigPrefix + p[4]
				}
				res, err := db.Exec(`INSERT OR IGNORE INTO firebase_resources(name,body) SELECT ?,? WHERE ?='' OR
					EXISTS (SELECT 1 FROM firebase_resources WHERE name=?)`, key, body, configKey, configKey)
				if err == nil {
					if n, _ := res.RowsAffected(); n == 0 {
						if configKey != "" {
							if _, err := firebaseGet(db, configKey); err != nil {
								firebaseResult(w, nil, err)
								return
							}
						}
						writeError(w, 409, "ALREADY_EXISTS", "Resource already exists.")
						return
					}
				}
				firebaseResult(w, item, err)
				return
			}
			item.Name = name
			body, _ := json.Marshal(item)
			res, err := db.Exec(`UPDATE firebase_resources SET body=? WHERE name=?`, body, key)
			if err == nil {
				if n, _ := res.RowsAffected(); n == 0 {
					err = sql.ErrNoRows
				}
			}
			firebaseResult(w, item, err)
		case r.Method == http.MethodDelete && !list:
			descendants := ""
			if kind == "configs" || r.URL.Query().Get("recursive") == "true" {
				descendants = key + "/"
			}
			res, err := db.Exec(`DELETE FROM firebase_resources WHERE name=? OR (?<>'' AND instr(name,?)=1)`, key, descendants, descendants)
			if err == nil {
				if n, _ := res.RowsAffected(); n == 0 {
					err = sql.ErrNoRows
				}
			}
			firebaseResult(w, struct{}{}, err)
		default:
			http.NotFound(w, r)
		}
	})
}

// RuntimeConfig returns a project's variables as the nested object consumed by
// firebase-functions. A function snapshots this object at deployment.
func (g *Gateway) RuntimeConfig(project string) (map[string]any, error) {
	db, err := g.firebaseDB(project)
	if err != nil {
		return nil, err
	}
	items, err := firebaseList(db, runtimeConfigPrefix, false)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, raw := range items {
		var v configValue
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		p := strings.SplitN(v.Name, "/", 6)
		if len(p) != 6 || p[4] != "variables" {
			continue
		}
		parts := append([]string{p[3]}, strings.Split(p[5], "/")...)
		node := out
		for _, key := range parts[:len(parts)-1] {
			next, ok := node[key].(map[string]any)
			if !ok {
				next = map[string]any{}
				node[key] = next
			}
			node = next
		}
		var value string
		if v.Text != nil {
			value = *v.Text
		}
		if v.Value != nil {
			data, err := base64.StdEncoding.DecodeString(*v.Value)
			if err != nil {
				return nil, errors.New("invalid Runtime Config variable value")
			}
			value = string(data)
		}
		node[parts[len(parts)-1]] = value
	}
	return out, nil
}
