package run

import (
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"context"
	"database/sql"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/anypb"
	"slices"
	"strings"

	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const latest = runpb.TrafficTargetAllocationType_TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST
const byRevision = runpb.TrafficTargetAllocationType_TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION

func validateTraffic(targets []*runpb.TrafficTarget) error {
	var total int32
	tags := map[string]bool{}
	for _, t := range targets {
		if t.Percent < 0 || t.Percent > 100 || t.Type != latest && t.Type != byRevision ||
			t.Type == byRevision && t.Revision == "" || t.Type == latest && t.Revision != "" {
			return status.Error(codes.InvalidArgument, "Invalid traffic target.")
		}
		if t.Tag != "" && (!serviceIDPattern.MatchString(t.Tag) || tags[t.Tag]) {
			return status.Errorf(codes.InvalidArgument, "Invalid or duplicate traffic tag %q.", t.Tag)
		}
		tags[t.Tag] = true
		total += t.Percent
	}
	if len(targets) > 0 && total != 100 {
		return status.Error(codes.InvalidArgument, "Traffic percentages must sum to 100.")
	}
	return nil
}

func splitTarget(id string) (tag, service string) {
	if tag, service, found := strings.Cut(id, "---"); found {
		return tag, service
	}
	return "", id
}

func shortRevision(revision string) string {
	return revision[strings.LastIndex(revision, "/")+1:]
}

func resolveTraffic(svc *runpb.Service, n serviceName, baseURL, revision string) []*runpb.TrafficTargetStatus {
	var out []*runpb.TrafficTargetStatus
	for _, t := range svc.Traffic {
		r := shortRevision(t.Revision)
		if t.Type == latest {
			r = shortRevision(revision)
		}
		target := &runpb.TrafficTargetStatus{Type: t.Type, Revision: r, Tag: t.Tag, Percent: t.Percent}
		if t.Tag != "" {
			target.Uri = strings.Replace(hostURL(baseURL, n), "http://", "http://"+t.Tag+"---", 1)
		}
		out = append(out, target)
	}
	return out
}

func targetsRevision(targets []*runpb.TrafficTargetStatus, revision string) bool {
	for _, t := range targets {
		if t.Revision == revision && (t.Percent > 0 || t.Tag != "") {
			return true
		}
	}
	return false
}

func pickRevision(targets []*runpb.TrafficTargetStatus, tag string, draw int) string {
	for _, t := range targets {
		if tag != "" {
			if t.Tag == tag {
				return t.Revision
			}
			continue
		}
		if draw < int(t.Percent) {
			return t.Revision
		}
		draw -= int(t.Percent)
	}
	return ""
}

func verifyTargets(db *sql.DB, n serviceName, targets []*runpb.TrafficTargetStatus, deploying string) error {
	for _, t := range targets {
		name := n.String() + "/revisions/" + t.Revision
		if name == deploying {
			continue
		}
		rev, err := revisionLocked(db, name)
		if err != nil {
			return err
		}
		if len(rev.Conditions) == 0 || rev.Conditions[0].State != runpb.Condition_CONDITION_SUCCEEDED {
			return status.Errorf(codes.FailedPrecondition, "Revision %q is not ready.", t.Revision)
		}
	}
	return nil
}

func pinnedTraffic(svc *runpb.Service) []*runpb.TrafficTarget {
	targets := svc.TrafficStatuses
	if len(targets) == 0 || targets[0].Revision == "" {
		return []*runpb.TrafficTarget{{Type: byRevision, Revision: shortRevision(svc.LatestReadyRevision), Percent: 100}}
	}
	out := make([]*runpb.TrafficTarget, 0, len(targets))
	for _, t := range targets {
		out = append(out, &runpb.TrafficTarget{Type: byRevision, Revision: t.Revision, Percent: t.Percent, Tag: t.Tag})
	}
	return out
}

func withoutNewTraffic(cur, next *runpb.Service) []*runpb.TrafficTarget {
	out := pinnedTraffic(cur)
	for _, t := range next.Traffic {
		if t.Type != latest || t.Tag == "" {
			continue
		}
		for _, pinned := range out {
			if pinned.Tag == t.Tag {
				pinned.Tag = ""
			}
		}
		out = append(out, &runpb.TrafficTarget{Type: latest, Tag: t.Tag})
	}
	return out
}

func (s *Service) DeleteRevision(ctx context.Context, r *runpb.DeleteRevisionRequest) (*longrunningpb.Operation, error) {
	svcName, id, _ := strings.Cut(r.GetName(), "/revisions/")
	if id != "" && strings.Contains(svcName, "/workerPools/") {
		return s.deleteWorkerRevision(svcName, r)
	}
	n, err := parseServiceName(svcName)
	if err != nil || id == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid revision name %q.", r.GetName())
	}
	s.mu.Lock()
	db, svc, err := s.loadLocked(n)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	op, err := s.deleteRevisionLocked(db, n, svc, r)
	s.mu.Unlock()
	if err == nil && !r.GetValidateOnly() {
		s.pool.Stop(ctx, r.GetName())
	}
	return op, err
}

func (s *Service) deleteRevisionLocked(db *sql.DB, n serviceName, svc *runpb.Service, r *runpb.DeleteRevisionRequest) (*longrunningpb.Operation, error) {
	rev, err := revisionLocked(db, r.GetName())
	if err != nil {
		return nil, err
	}
	if r.GetEtag() != "" && r.GetEtag() != rev.Etag {
		return nil, status.Error(codes.Aborted, "The revision has changed since it was read.")
	}
	if svc.Reconciling {
		return nil, status.Error(codes.FailedPrecondition, "The service is being deployed.")
	}
	targets := svc.TrafficStatuses
	if len(targets) == 0 || targets[0].Revision == "" {
		targets = resolveTraffic(svc, n, s.opts.BaseURL, svc.LatestReadyRevision)
	}
	for _, t := range targets {
		if t.Revision == shortRevision(rev.Name) && t.Percent > 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "Revision %q cannot be deleted because it is serving traffic.", t.Revision)
		}
	}
	if rev.Name == svc.LatestCreatedRevision || rev.Name == svc.LatestReadyRevision {
		return nil, status.Errorf(codes.FailedPrecondition, "Revision %q cannot be deleted because it is the latest revision of the service.", shortRevision(rev.Name))
	}
	value, err := anypb.New(rev)
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: n.parent() + "/operations/" + randomUUID(), Done: true, Result: &longrunningpb.Operation_Response{Response: value}}
	if r.GetValidateOnly() {
		return op, nil
	}
	svc.Traffic = slices.DeleteFunc(svc.Traffic, func(t *runpb.TrafficTarget) bool {
		return t.Type == byRevision && shortRevision(t.Revision) == shortRevision(rev.Name)
	})
	svc.TrafficStatuses = slices.DeleteFunc(targets, func(t *runpb.TrafficTargetStatus) bool {
		return t.Revision == shortRevision(rev.Name)
	})
	spec, err := protojson.Marshal(svc)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM run_revisions WHERE name = ?", rev.Name); err != nil {
		return nil, err
	}
	if _, err := tx.Exec("UPDATE run_services SET spec = ? WHERE name = ?", string(spec), svc.Name); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return op, s.SaveLocked(db, op)
}
