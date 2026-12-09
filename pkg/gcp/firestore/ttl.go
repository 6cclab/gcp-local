package firestore

// TTL policies: a field with a ttlConfig (google_firestore_field ttl_config)
// marks its documents for deletion once the field's timestamp has passed.
// Google deletes them within 24 hours of expiry; here a sweep runs every
// TTLInterval (a minute) and deletes every document whose timestamp is at or
// before the clock. The sweep deletes through the emulator's own API, so
// Firestore triggers fire for each delete as they do for any other.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// ttlBatch is how many expired documents one query reads. A sweep repeats
// until a query comes back short.
const ttlBatch = 500

// ttlLoop sweeps on the TTLInterval until the service closes.
func (s *Service) ttlLoop() {
	t := time.NewTicker(s.opts.TTLInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			if _, err := s.ExpireDocuments(s.ctx); err != nil && s.ctx.Err() == nil {
				log.Printf("firestore: TTL sweep: %v", err)
			}
		case <-s.ctx.Done():
			return
		}
	}
}

// ttlField is a field with a TTL policy: the database, the collection group
// and the field path.
type ttlField struct{ database, group, path string }

// ttlFields lists every field with a TTL policy, in every project.
func (s *Service) ttlFields() ([]ttlField, error) {
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return nil, err
	}
	var out []ttlField
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, project := range projects {
		db, err := s.db(project)
		if err != nil {
			return nil, err
		}
		fields, err := list(db, "fs_fields", "projects/"+project+"/", func() *adminpb.Field { return &adminpb.Field{} })
		if err != nil {
			return nil, err
		}
		for _, f := range fields {
			p := strings.Split(f.Name, "/")
			if f.TtlConfig != nil && len(p) == 8 {
				out = append(out, ttlField{strings.Join(p[:4], "/"), p[5], p[7]})
			}
		}
	}
	return out, nil
}

// ExpireDocuments deletes the documents whose TTL field is at or before the
// clock, and returns how many it deleted. While the emulator isn't running
// there is nothing to delete (it starts with the first request for data).
func (s *Service) ExpireDocuments(ctx context.Context) (int, error) {
	addr := s.emulatorAddr()
	if addr == "" {
		return 0, nil
	}
	fields, err := s.ttlFields()
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, f := range fields {
		for {
			names, err := s.expired(ctx, addr, f)
			if err != nil {
				return deleted, err
			}
			for _, name := range names {
				if err := s.emulatorDo(ctx, http.MethodDelete, addr, "/v1/"+name, nil, nil); err != nil {
					return deleted, err
				}
				deleted++
			}
			if len(names) > 0 {
				s.touch(f.database, true)
			}
			if len(names) < ttlBatch {
				break
			}
		}
	}
	return deleted, nil
}

// expired asks the emulator for the documents of f's collection group whose
// timestamp has passed. A value that isn't a timestamp never matches the
// timestamp bound, as in Google's TTL.
func (s *Service) expired(ctx context.Context, addr string, f ttlField) ([]string, error) {
	query := map[string]any{"structuredQuery": map[string]any{
		"from": []any{map[string]any{"collectionId": f.group, "allDescendants": true}},
		"where": map[string]any{"fieldFilter": map[string]any{
			"field": map[string]any{"fieldPath": f.path},
			"op":    "LESS_THAN_OR_EQUAL",
			"value": map[string]any{"timestampValue": s.opts.Now().UTC().Format(time.RFC3339Nano)},
		}},
		"limit": ttlBatch,
	}}
	var rows []struct {
		Document struct{ Name string }
	}
	if err := s.emulatorDo(ctx, http.MethodPost, addr, "/v1/"+f.database+"/documents:runQuery", query, &rows); err != nil {
		return nil, err
	}
	var names []string
	for _, r := range rows {
		if r.Document.Name != "" { // a row without one only carries a read time
			names = append(names, r.Document.Name)
		}
	}
	return names, nil
}

// emulatorDo calls the emulator's REST API as the admin (no security rules).
func (s *Service) emulatorDo(ctx context.Context, method, addr, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, _ := json.Marshal(in)
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer owner")
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 1<<10))
		return fmt.Errorf("the emulator answered %d to %s %s: %s", res.StatusCode, method, path, strings.TrimSpace(string(msg)))
	}
	if out != nil {
		return json.NewDecoder(res.Body).Decode(out)
	}
	return nil
}
