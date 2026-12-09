package firestore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/scanner"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

func rulesPath(path string) (string, bool) {
	name, ok := strings.CutPrefix(strings.TrimSuffix(path, ":securityRules"), "/emulator/v1/")
	if !ok || !strings.HasSuffix(path, ":securityRules") {
		return "", false
	}
	p := strings.Split(name, "/")
	if len(p) == 2 && p[0] == "projects" && gcplocal.ValidateProjectID(p[1]) == nil {
		return p[1], true
	}
	project, err := parseDatabase(name)
	return project, err == nil
}

func (s *Service) applyRules(ctx context.Context, addr, path string, data []byte) (int, []byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://"+addr+path, bytes.NewReader(data))
	if err != nil {
		return 0, nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return 0, nil, false, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	var result struct{ Issues []struct{ Severity string } }
	accepted := res.StatusCode/100 == 2 && json.Unmarshal(body, &result) == nil
	for _, issue := range result.Issues {
		if issue.Severity == "ERROR" {
			accepted = false
		}
	}
	return res.StatusCode, body, accepted, err
}

func (s *Service) serveRules(w http.ResponseWriter, req *http.Request, project string) {
	data, err := readRulesBody(req)
	if err != nil {
		fail(w, req, err)
		return
	}
	// Make the project visible to the replay pass before starting it.
	s.mu.Lock()
	db, err := s.db(project)
	s.mu.Unlock()
	if err != nil {
		fail(w, req, err)
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), startWait)
	defer cancel()
	addr, err := s.wait(ctx)
	if err != nil {
		fail(w, req, status.Error(codes.Unavailable, err.Error()))
		return
	}
	s.rulesMu.Lock()
	defer s.rulesMu.Unlock()
	path := req.URL.Path
	// The project endpoint is an alias of the default database endpoint.
	key := path
	if path == "/emulator/v1/projects/"+project+":securityRules" {
		key = "/emulator/v1/projects/" + project + "/databases/(default):securityRules"
	}
	code, body, accepted, err := s.applyRules(ctx, addr, path, data)
	if err == nil && accepted {
		_, err = db.Exec(`INSERT INTO fs_rules(path, body) VALUES (?, ?) ON CONFLICT(path) DO UPDATE SET body = excluded.body`, key, data)
	}
	if err != nil {
		fail(w, req, status.Error(codes.Internal, err.Error()))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func readRulesBody(req *http.Request) ([]byte, error) {
	const maxRules = 1 << 20
	data, err := io.ReadAll(io.LimitReader(req.Body, maxRules+1))
	if err != nil || len(data) > maxRules || !json.Valid(data) {
		return nil, status.Error(codes.InvalidArgument, "Invalid rules request.")
	}
	return data, nil
}

func (s *Service) reloadRules(addr string) error {
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	for _, project := range projects {
		s.mu.Lock()
		db, err := s.db(project)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		rows, err := db.Query(`SELECT path, body FROM fs_rules ORDER BY path`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var path string
			var data []byte
			if err = rows.Scan(&path, &data); err != nil {
				break
			}
			_, body, accepted, applyErr := s.applyRules(s.ctx, addr, path, data)
			if applyErr != nil || !accepted {
				err = fmt.Errorf("reload Firestore rules for %s: %s %v", path, body, applyErr)
				break
			}
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

type rulesRelease struct {
	Name        string `json:"name"`
	RulesetName string `json:"rulesetName"`
	CreateTime  string `json:"createTime"`
	UpdateTime  string `json:"updateTime"`
}

type rulesetRecord struct {
	Name       string          `json:"name"`
	Source     json.RawMessage `json:"source"`
	CreateTime string          `json:"createTime"`
}

// RulesHandler serves the Firebase Rules ruleset and release resources.
func (s *Service) RulesHandler() http.Handler {
	return iamcheck.FirebaseRules(s.opts.RulesGuard, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		out, err := s.firebaseRules(req)
		if err != nil {
			fail(w, req, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
}

func rulesJSON(db *sql.DB, table, name string) (json.RawMessage, error) {
	var body []byte
	err := db.QueryRow(`SELECT body FROM `+table+` WHERE name = ?`, name).Scan(&body)
	if err == sql.ErrNoRows {
		err = status.Errorf(codes.NotFound, "%s does not exist.", name)
	}
	return body, err
}

func (s *Service) firebaseRules(req *http.Request) (any, error) {
	path := strings.TrimPrefix(req.URL.Path, "/firebaserules")
	parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 5)
	if len(parts) == 3 && parts[0] == "v1" && parts[1] == "projects" && req.Method == http.MethodPost {
		if project, ok := strings.CutSuffix(parts[2], ":test"); ok && gcplocal.ValidateProjectID(project) == nil {
			data, err := readRulesBody(req)
			if err != nil {
				return nil, err
			}
			var test struct{ Source json.RawMessage }
			if json.Unmarshal(data, &test) != nil || len(test.Source) == 0 {
				return nil, status.Error(codes.InvalidArgument, "A rules test needs a source.")
			}
			if storageRulesSource(test.Source) {
				return struct{}{}, nil
			}
			result, _, err := s.compileRules(req.Context(), project, test.Source)
			return json.RawMessage(result), err
		}
	}
	if len(parts) < 4 || parts[0] != "v1" || parts[1] != "projects" || gcplocal.ValidateProjectID(parts[2]) != nil {
		return nil, status.Error(codes.InvalidArgument, "Invalid Firebase Rules resource name.")
	}
	project, collection := parts[2], parts[3]
	name := strings.Join(parts[1:], "/")
	parent := "projects/" + project
	var table string
	switch collection {
	case "rulesets":
		table = "fs_rulesets"
	case "releases":
		table = "fs_releases"
	default:
		return nil, status.Error(codes.NotFound, "Unknown Firebase Rules collection.")
	}
	s.mu.Lock()
	db, err := s.db(project)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	now := s.opts.Now().UTC().Format(time.RFC3339Nano)
	switch req.Method {
	case http.MethodGet:
		if len(parts) == 5 {
			return rulesJSON(db, table, name)
		}
		rows, err := db.Query(`SELECT body FROM ` + table + ` ORDER BY name`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []json.RawMessage{}
		for rows.Next() {
			var body []byte
			if err := rows.Scan(&body); err != nil {
				return nil, err
			}
			out = append(out, body)
		}
		return map[string]any{collection: out}, rows.Err()
	case http.MethodPost, http.MethodPatch:
		data, err := readRulesBody(req)
		if err != nil {
			return nil, err
		}
		if collection == "rulesets" && len(parts) == 4 && req.Method == http.MethodPost {
			record := &rulesetRecord{}
			if json.Unmarshal(data, record) != nil || len(record.Source) == 0 || string(record.Source) == "null" {
				return nil, status.Error(codes.InvalidArgument, "A ruleset needs a source.")
			}
			if !storageRulesSource(record.Source) {
				body, valid, err := s.compileRules(req.Context(), project, record.Source)
				if err != nil {
					return nil, err
				}
				if !valid {
					return nil, status.Errorf(codes.InvalidArgument, "The emulator rejected these rules: %s", body)
				}
			}
			record.Name, record.CreateTime = name+"/"+randomUUID(), now
			body, _ := json.Marshal(record)
			_, err = db.Exec(`INSERT INTO fs_rulesets(name, body) VALUES (?, ?)`, record.Name, body)
			return record, err
		}
		if collection != "releases" {
			break
		}
		var request struct {
			rulesRelease
			Release *rulesRelease `json:"release"`
		}
		if json.Unmarshal(data, &request) != nil {
			return nil, status.Error(codes.InvalidArgument, "Invalid release.")
		}
		release := &request.rulesRelease
		if request.Release != nil {
			release = request.Release
		}
		if req.Method == http.MethodPatch && len(parts) == 5 {
			release.Name = name
		}
		if !strings.HasPrefix(release.RulesetName, parent+"/rulesets/") {
			return nil, status.Error(codes.InvalidArgument, "The release and ruleset must be in the same project.")
		}
		path, err := releaseRulesPath(parent, release.Name)
		if err != nil {
			return nil, err
		}
		rules, err := rulesJSON(db, "fs_rulesets", release.RulesetName)
		if err != nil {
			return nil, err
		}
		var record rulesetRecord
		if err := json.Unmarshal(rules, &record); err != nil {
			return nil, err
		}
		s.rulesMu.Lock()
		defer s.rulesMu.Unlock()
		release.CreateTime, release.UpdateTime = now, now
		old, err := rulesJSON(db, "fs_releases", release.Name)
		if req.Method == http.MethodPost && err == nil {
			return nil, status.Error(codes.AlreadyExists, "The release already exists.")
		}
		if req.Method == http.MethodPatch {
			if err != nil {
				return nil, err
			}
			var existing rulesRelease
			if err := json.Unmarshal(old, &existing); err != nil {
				return nil, err
			}
			release.CreateTime = existing.CreateTime
		}
		if path == "" {
			body, _ := json.Marshal(release)
			_, err := db.Exec(`INSERT INTO fs_releases(name, body) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET body = excluded.body`, release.Name, body)
			return release, err
		}
		ctx, cancel := context.WithTimeout(req.Context(), startWait)
		defer cancel()
		addr, err := s.wait(ctx)
		if err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		rules, _ = json.Marshal(map[string]json.RawMessage{"rules": record.Source})
		_, response, accepted, err := s.applyRules(ctx, addr, path, rules)
		if err != nil {
			return nil, err
		}
		if !accepted {
			return nil, status.Errorf(codes.InvalidArgument, "The emulator rejected these rules: %s", response)
		}
		tx, err := db.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		body, _ := json.Marshal(release)
		if _, err := tx.Exec(`INSERT INTO fs_releases(name, body) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET body = excluded.body`, release.Name, body); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`INSERT INTO fs_rules(path, body) VALUES (?, ?) ON CONFLICT(path) DO UPDATE SET body = excluded.body`, path, rules); err != nil {
			return nil, err
		}
		return release, tx.Commit()
	case http.MethodDelete:
		if collection == "rulesets" && len(parts) == 5 {
			s.rulesMu.Lock()
			defer s.rulesMu.Unlock()
			var used bool
			if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM fs_releases WHERE json_extract(CAST(body AS TEXT), '$.rulesetName') = ?)`, name).Scan(&used); err != nil {
				return nil, err
			}
			if used {
				return nil, status.Error(codes.FailedPrecondition, "The ruleset is used by a release.")
			}
			res, err := db.Exec(`DELETE FROM fs_rulesets WHERE name = ?`, name)
			if err != nil {
				return nil, err
			}
			if count, _ := res.RowsAffected(); count == 0 {
				return nil, status.Errorf(codes.NotFound, "%s does not exist.", name)
			}
			return struct{}{}, nil
		}
		if collection == "releases" && len(parts) == 5 {
			return struct{}{}, s.deleteRelease(req.Context(), db, parent, name)
		}
	}
	return nil, status.Error(codes.Unimplemented, "This Firebase Rules operation is not supported.")
}

func releaseRulesPath(parent, name string) (string, error) {
	release, ok := strings.CutPrefix(name, parent+"/releases/")
	if bucket, storage := strings.CutPrefix(release, "firebase.storage/"); ok && storage && bucket != "" && !strings.Contains(bucket, "/") {
		return "", nil
	}
	id := "(default)"
	if release != "cloud.firestore" {
		id, ok = strings.CutPrefix(release, "cloud.firestore/")
	}
	if !ok || !validDatabaseID(id) {
		return "", status.Errorf(codes.InvalidArgument, "Invalid Firestore release name %q.", name)
	}
	return "/emulator/v1/" + parent + "/databases/" + id + ":securityRules", nil
}

// Cloud Storage stores the source and release without running a rules compiler.
func storageRulesSource(source json.RawMessage) bool {
	var files struct{ Files []struct{ Content string } }
	if json.Unmarshal(source, &files) != nil {
		return false
	}
	for _, file := range files.Files {
		var tokens scanner.Scanner
		tokens.Init(strings.NewReader(file.Content))
		tokens.Error = func(*scanner.Scanner, string) {}
		for token := tokens.Scan(); token != scanner.EOF; token = tokens.Scan() {
			if token == scanner.Ident && tokens.TokenText() == "service" {
				return tokens.Scan() == scanner.Ident && tokens.TokenText() == "firebase" &&
					tokens.Scan() == '.' && tokens.Scan() == scanner.Ident && tokens.TokenText() == "storage" && tokens.Scan() == '{'
			}
		}
	}

	return false
}

func (s *Service) compileRules(ctx context.Context, project string, source json.RawMessage) ([]byte, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, startWait)
	defer cancel()
	addr, err := s.wait(ctx)
	if err != nil {
		return nil, false, status.Error(codes.Unavailable, err.Error())
	}
	scratch, clear := s.scratchDB(ctx, addr, "projects/"+project+"/databases/(default)")
	defer clear()
	body, _ := json.Marshal(map[string]json.RawMessage{"rules": source})
	_, result, accepted, err := s.applyRules(ctx, addr, "/emulator/v1/"+scratch+":securityRules", body)
	return result, accepted, err
}

func (s *Service) deleteRelease(ctx context.Context, db *sql.DB, parent, name string) error {
	path, err := releaseRulesPath(parent, name)
	if err != nil {
		return err
	}
	if path == "" {
		s.rulesMu.Lock()
		defer s.rulesMu.Unlock()
		if _, err := rulesJSON(db, "fs_releases", name); err != nil {
			return err
		}
		_, err := db.Exec(`DELETE FROM fs_releases WHERE name = ?`, name)
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, startWait)
	defer cancel()
	addr, err := s.wait(ctx)
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	s.rulesMu.Lock()
	defer s.rulesMu.Unlock()
	if _, err := rulesJSON(db, "fs_releases", name); err != nil {
		return err
	}
	// With no active release, client requests have no rule that grants access.
	closed := []byte(`{"rules":{"files":[{"name":"firestore.rules","content":"service cloud.firestore { match /databases/{db}/documents { match /{document=**} { allow read, write: if false; } } }"}]}}`)
	_, body, accepted, err := s.applyRules(ctx, addr, path, closed)
	if err != nil {
		return err
	}
	if !accepted {
		return status.Errorf(codes.Internal, "The emulator didn't clear the active rules: %s", body)
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM fs_releases WHERE name = ?`, name); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO fs_rules(path, body) VALUES (?, ?) ON CONFLICT(path) DO UPDATE SET body = excluded.body`, path, closed); err != nil {
		return err
	}
	return tx.Commit()
}
