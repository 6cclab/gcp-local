package bigtable

import (
	"context"
	"sort"
	"strings"

	"cloud.google.com/go/bigtable/admin/apiv2/adminpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// Emulator states, for the console.
const (
	StateNotStarted = "not started"
	StateStarting   = "starting"
	StateRunning    = "running"
	StateFailed     = "failed"
)

// Summary is a project's Bigtable as the console shows it.
type Summary struct {
	State     string // one of the State constants
	Error     string // why it failed
	Instances []InstanceSummary
}

// InstanceSummary is one instance with its clusters and tables.
type InstanceSummary struct {
	ID       string
	Type     string // PRODUCTION or DEVELOPMENT
	Clusters []string
	Tables   []string
}

// Summary reports the emulator's state and a project's instances.
func (s *Service) Summary(_ context.Context, project string) (Summary, error) {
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
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return sum, err
	}
	prefix := "projects/" + project + "/instances/"
	insts, err := list(db, "bt_instances", prefix, func() *adminpb.Instance { return &adminpb.Instance{} })
	if err != nil {
		return sum, err
	}
	for _, inst := range insts {
		is := InstanceSummary{ID: strings.TrimPrefix(inst.Name, prefix), Type: inst.Type.String()}
		cs, err := list(db, "bt_clusters", inst.Name+"/clusters/", func() *adminpb.Cluster { return &adminpb.Cluster{} })
		if err != nil {
			return sum, err
		}
		for _, c := range cs {
			is.Clusters = append(is.Clusters, strings.TrimPrefix(c.Name, inst.Name+"/clusters/"))
		}
		ts, err := list(db, "bt_tables", inst.Name+"/tables/", func() *adminpb.Table { return &adminpb.Table{} })
		if err != nil {
			return sum, err
		}
		for _, t := range ts {
			is.Tables = append(is.Tables, strings.TrimPrefix(t.Name, inst.Name+"/tables/"))
		}
		sort.Strings(is.Clusters)
		sort.Strings(is.Tables)
		sum.Instances = append(sum.Instances, is)
	}
	return sum, nil
}
