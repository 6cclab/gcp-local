package firestore

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// Emulator states, as Summary reports them.
const (
	StateNotStarted = "not started"
	StateStarting   = "starting"
	StateRunning    = "running"
	StateFailed     = "failed"
)

// Summary is a project's Firestore as the console shows it.
type Summary struct {
	State     string // one of the State constants
	Error     string // why it failed
	Databases []DatabaseSummary
}

// DatabaseSummary is one database: Created means through the Admin API
// (IaC); others exist because something used them.
type DatabaseSummary struct {
	ID          string
	Created     bool
	Location    string
	Collections []string // root collections, while the emulator runs
}

// Summary reports the emulator's state and a project's databases.
func (s *Service) Summary(ctx context.Context, project string) (Summary, error) {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return Summary{}, err
	}
	var sum Summary
	select {
	case <-s.ready:
		if s.startErr != nil {
			sum.State, sum.Error = StateFailed, s.startErr.Error()
		} else {
			sum.State = StateRunning
		}
	default:
		sum.State = StateNotStarted
		if s.requested.Load() {
			sum.State = StateStarting
		}
	}

	prefix := "projects/" + project + "/databases/"
	dbs := map[string]*DatabaseSummary{}
	s.mu.Lock()
	db, err := s.db(project)
	if err != nil {
		s.mu.Unlock()
		return sum, err
	}
	created, err := list(db, "fs_databases", prefix, func() *adminpb.Database { return &adminpb.Database{} })
	for _, d := range created {
		id := strings.TrimPrefix(d.Name, prefix)
		dbs[id] = &DatabaseSummary{ID: id, Created: true, Location: d.LocationId}
	}
	for name := range s.seen {
		if id, ok := strings.CutPrefix(name, prefix); ok && dbs[id] == nil {
			dbs[id] = &DatabaseSummary{ID: id}
		}
	}
	s.mu.Unlock()
	if err != nil {
		return sum, err
	}
	for _, d := range dbs {
		if sum.State == StateRunning {
			d.Collections = s.rootCollections(ctx, prefix+d.ID)
		}
		sum.Databases = append(sum.Databases, *d)
	}
	sort.Slice(sum.Databases, func(i, j int) bool { return sum.Databases[i].ID < sum.Databases[j].ID })
	return sum, nil
}

func (s *Service) rootCollections(ctx context.Context, database string) []string {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+s.addr+"/v1/"+database+"/documents:listCollectionIds", bytes.NewReader([]byte("{}")))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer owner") // admin: no security rules
	res, err := s.client.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	var out struct{ CollectionIds []string }
	json.NewDecoder(res.Body).Decode(&out)
	return out.CollectionIds
}
