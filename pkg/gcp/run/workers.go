package run

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/genproto/googleapis/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

const workerSchema = `
CREATE TABLE run_worker_pools (name TEXT PRIMARY KEY, spec TEXT NOT NULL);
`

type workerInstance struct {
	stop  func(context.Context)
	names []string
}

func workerName(name string) (serviceName, error) {
	if strings.Count(name, "/") != 5 || !strings.Contains(name, "/workerPools/") {
		return serviceName{}, status.Errorf(codes.InvalidArgument, "Invalid worker pool name %q.", name)
	}
	return parseServiceName(strings.Replace(name, "/workerPools/", "/services/", 1))
}

func loadWorker(db *sql.DB, name string) (*runpb.WorkerPool, error) {
	p := &runpb.WorkerPool{}
	ok, err := loadSpec(db, "run_worker_pools", name, p)
	if err == nil && !ok {
		err = status.Errorf(codes.NotFound, "Worker pool %s was not found.", name)
	}
	return p, err
}

func (s *Service) CreateWorkerPool(_ context.Context, r *runpb.CreateWorkerPoolRequest) (*longrunningpb.Operation, error) {
	id := r.GetWorkerPoolId()
	if id == "" {
		id = "worker-" + randomUUID()[:8]
	}
	return s.putWorker(r.GetParent()+"/workerPools/"+id, r.GetWorkerPool(), true, false, r.GetValidateOnly(), false, nil)
}

func (s *Service) UpdateWorkerPool(_ context.Context, r *runpb.UpdateWorkerPoolRequest) (*longrunningpb.Operation, error) {
	return s.putWorker(r.GetWorkerPool().GetName(), r.GetWorkerPool(), false, r.GetAllowMissing(), r.GetValidateOnly(), r.GetForceNewRevision(), r.GetUpdateMask())
}

func (s *Service) putWorker(name string, input *runpb.WorkerPool, create, allowMissing, validate, force bool, mask *fieldmaskpb.FieldMask) (*longrunningpb.Operation, error) {
	n, err := workerName(name)
	if err != nil {
		return nil, err
	}
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	s.mu.Lock()
	db, err := s.db(n.Project)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	old, err := loadWorker(db, name)
	s.mu.Unlock()
	exists := err == nil
	switch {
	case exists && create:
		return nil, status.Errorf(codes.AlreadyExists, "Worker pool %s already exists.", name)
	case !exists && (status.Code(err) != codes.NotFound || !create && !allowMissing):
		return nil, err
	}
	if input == nil {
		return nil, status.Error(codes.InvalidArgument, "The worker pool is required.")
	}
	p := proto.Clone(input).(*runpb.WorkerPool)
	if exists && len(mask.GetPaths()) != 0 {
		p = proto.Clone(old).(*runpb.WorkerPool)
		if err := rest.ApplyMask(p, input, mask.Paths, "name", "uid", "generation"); err != nil {
			return nil, err
		}
	}
	p.Name = name
	p.UpdateTime = timestamppb.New(s.opts.Now())
	p.Uid, p.CreateTime, p.Generation = randomUUID(), p.UpdateTime, 1
	if exists {
		if input.Etag != "" && input.Etag != old.Etag {
			return nil, status.Error(codes.Aborted, "The worker pool has changed since you read it.")
		}
		p.Uid, p.CreateTime, p.Generation = old.Uid, old.CreateTime, old.Generation+1
	}
	p.Etag = randomUUID()
	p.Creator = "gcp-local"
	if p.LaunchStage == api.LaunchStage_LAUNCH_STAGE_UNSPECIFIED {
		p.LaunchStage = api.LaunchStage_GA
	}
	if p.Scaling == nil {
		p.Scaling = &runpb.WorkerPoolScaling{}
	}
	if p.Scaling.ManualInstanceCount == nil {
		p.Scaling.ManualInstanceCount = proto.Int32(1)
	}
	if p.Scaling.GetManualInstanceCount() < 0 {
		return nil, status.Error(codes.InvalidArgument, "Manual instance count must be zero or more.")
	}
	t := p.GetTemplate()
	if len(t.GetContainers()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The worker pool needs a template with a container.")
	}
	if _, err := startOrder(t.Containers); err != nil {
		return nil, err
	}
	for _, c := range t.Containers {
		if len(c.Ports) != 0 {
			return nil, status.Error(codes.InvalidArgument, "Worker pool containers cannot expose an ingress port.")
		}
		if err := validateContainer(c, false); err != nil {
			return nil, err
		}
		if err := checkVolumes(t.Volumes, c.VolumeMounts); err != nil {
			return nil, err
		}
	}
	if t.ServiceAccount == "" {
		t.ServiceAccount = computeServiceAccount(n.Project)
	}
	revision := t.Revision
	if exists && !force && proto.Equal(t, old.Template) {
		revision = shortRevision(old.LatestReadyRevision)
	} else if revision == "" {
		revision = fmt.Sprintf("%s-%05d-lcl", n.ID, p.Generation)
	}
	if strings.ContainsAny(revision, "/%") {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid revision name %q.", revision)
	}
	rev := name + "/revisions/" + revision
	p.LatestCreatedRevision, p.LatestReadyRevision = rev, rev
	p.Reconciling, p.ObservedGeneration = false, p.Generation
	p.TerminalCondition = &runpb.Condition{Type: "Ready", State: runpb.Condition_CONDITION_SUCCEEDED, LastTransitionTime: p.UpdateTime}
	p.InstanceSplitStatuses, err = workerSplits(p)
	if err != nil {
		return nil, err
	}
	for _, split := range p.InstanceSplitStatuses {
		if split.Revision == revision {
			continue
		}
		if _, err := revisionLocked(db, name+"/revisions/"+split.Revision); status.Code(err) == codes.NotFound {
			return nil, status.Errorf(codes.InvalidArgument, "Worker pool revision %s was not found.", split.Revision)
		} else if err != nil {
			return nil, err
		}
	}
	parent, _, _ := strings.Cut(name, "/workerPools/")
	if validate {
		return validatedWorkerOp(parent, p)
	}
	_, err = revisionLocked(db, rev)
	newRevision := status.Code(err) == codes.NotFound
	if err != nil && !newRevision {
		return nil, err
	}
	if !newRevision && (!exists || rev != old.LatestReadyRevision || !proto.Equal(old.Template, t)) {
		return nil, status.Errorf(codes.AlreadyExists, "Worker pool revision %s already exists.", revision)
	}
	if newRevision {
		for _, c := range t.Containers {
			if err := s.pull(c.Image); err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
		}
		revision := &runpb.Revision{
			Name: rev, Service: name, Uid: randomUUID(), Etag: randomUUID(),
			Generation: p.Generation, ObservedGeneration: p.Generation, LaunchStage: p.LaunchStage,
			CreateTime: p.UpdateTime, UpdateTime: p.UpdateTime, Creator: p.Creator,
			Labels: t.Labels, Annotations: t.Annotations, Containers: t.Containers, Volumes: t.Volumes,
			ServiceAccount: t.ServiceAccount, VpcAccess: t.VpcAccess, Sandboxes: t.Sandboxes,
			EncryptionKey: t.EncryptionKey, ServiceMesh: t.ServiceMesh, NodeSelector: t.NodeSelector,
			GpuZonalRedundancyDisabled: t.GpuZonalRedundancyDisabled, Client: t.Client, ClientVersion: t.ClientVersion,
			EncryptionKeyRevocationAction: t.EncryptionKeyRevocationAction, EncryptionKeyShutdownDuration: t.EncryptionKeyShutdownDuration,
			Conditions: []*runpb.Condition{p.TerminalCondition},
		}
		if err := s.saveRevisionLocked(db, revision); err != nil {
			return nil, err
		}
	}
	rollback := func() {
		if newRevision {
			_, _ = db.Exec(`DELETE FROM run_revisions WHERE name = ?`, rev)
		}
		if exists {
			_ = s.reconcileWorker(s.ctx, db, n, old)
		} else {
			s.stopWorkers(s.ctx, name)
		}
	}
	if err := s.reconcileWorker(s.ctx, db, n, p); err != nil {
		rollback()
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err := saveSpec(db, "run_worker_pools", name, "", "", p); err != nil {
		rollback()
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finishWorkerOp(db, parent, p)
}

func validatedWorkerOp(parent string, p *runpb.WorkerPool) (*longrunningpb.Operation, error) {
	a, err := anypb.New(p)
	return &longrunningpb.Operation{Name: parent + "/operations/validate", Done: true, Metadata: a,
		Result: &longrunningpb.Operation_Response{Response: a}}, err
}

func (s *Service) finishWorkerOp(db *sql.DB, parent string, p *runpb.WorkerPool) (*longrunningpb.Operation, error) {
	op, err := s.jobOpLocked(db, parent, p)
	if err != nil {
		return nil, err
	}
	return op, s.FinishLocked(db, op, p, nil)
}

func workerSplits(p *runpb.WorkerPool) ([]*runpb.InstanceSplitStatus, error) {
	latest := shortRevision(p.LatestReadyRevision)
	splits := p.InstanceSplits
	if len(splits) == 0 {
		splits = []*runpb.InstanceSplit{{Type: runpb.InstanceSplitAllocationType_INSTANCE_SPLIT_ALLOCATION_TYPE_LATEST, Percent: 100}}
	}
	var total int
	out := make([]*runpb.InstanceSplitStatus, 0, len(splits))
	for _, split := range splits {
		revision := shortRevision(split.Revision)
		switch split.Type {
		case runpb.InstanceSplitAllocationType_INSTANCE_SPLIT_ALLOCATION_TYPE_LATEST:
			revision = latest
		case runpb.InstanceSplitAllocationType_INSTANCE_SPLIT_ALLOCATION_TYPE_REVISION:
		default:
			return nil, status.Error(codes.InvalidArgument, "Each instance split needs an allocation type.")
		}
		if revision == "" || split.Percent < 0 || split.Percent > 100 {
			return nil, status.Error(codes.InvalidArgument, "An instance split needs a revision and a percentage from 0 to 100.")
		}
		total += int(split.Percent)
		out = append(out, &runpb.InstanceSplitStatus{Type: split.Type, Revision: revision, Percent: split.Percent})
	}
	if total != 100 {
		return nil, status.Error(codes.InvalidArgument, "Instance split percentages must total 100.")
	}
	return out, nil
}

// workerCounts assigns leftover instances to the largest fractional shares.
func workerCounts(p *runpb.WorkerPool) map[string]int {
	type share struct {
		revision  string
		remainder int
	}
	counts := map[string]int{}
	percent := map[string]int{}
	var shares []share
	for _, split := range p.InstanceSplitStatuses {
		if _, ok := percent[split.Revision]; !ok {
			shares = append(shares, share{revision: split.Revision})
		}
		percent[split.Revision] += int(split.Percent)
	}
	total := int(p.Scaling.GetManualInstanceCount())
	left := total
	for i := range shares {
		revision := shares[i].revision
		portion := total * percent[revision]
		counts[revision], shares[i].remainder = portion/100, portion%100
		left -= counts[revision]
	}
	sort.SliceStable(shares, func(i, j int) bool { return shares[i].remainder > shares[j].remainder })
	for _, share := range shares[:left] {
		counts[share.revision]++
	}
	return counts
}

func (s *Service) reconcileWorker(ctx context.Context, db *sql.DB, n serviceName, p *runpb.WorkerPool) error {
	desired := workerCounts(p)
	for key, instances := range s.workers {
		revision, own := strings.CutPrefix(key, p.Name+"/revisions/")
		if !own {
			continue
		}
		kept := instances[:0]
		for _, instance := range instances {
			if len(kept) < desired[revision] && s.workerAlive(ctx, instance) {
				kept = append(kept, instance)
			} else {
				instance.stop(ctx)
			}
		}
		if len(kept) == 0 {
			delete(s.workers, key)
		} else {
			s.workers[key] = kept
		}
	}
	for revision, count := range desired {
		key := p.Name + "/revisions/" + revision
		if len(s.workers[key]) >= count {
			continue
		}
		t, err := revisionLocked(db, key)
		if err != nil {
			return err
		}
		svc := &runpb.Service{Template: &runpb.RevisionTemplate{Containers: t.Containers}}
		labels := s.containerLabels()
		labels["gcp-local.workerPool"], labels["gcp-local.revision"] = p.Name, key
		for len(s.workers[key]) < count {
			name := "gcp-local-worker-" + s.stateKey + "-" + n.ID + "-" + randomUUID()
			instance := workerInstance{}
			group := containerGroup{containers: t.Containers, volumes: t.Volumes, foreground: -1, started: func(name string) {
				instance.names = append(instance.names, name)
			}, spec: func(ctx context.Context, i int) (containers.Container, error) {
				c, err := s.container(ctx, n, svc, key, i)
				delete(c.Env, "PORT")
				c.Port = ""
				return c, err
			}}
			_, stop, err := s.startGroup(ctx, n, name, labels, group)
			if err != nil {
				return err
			}
			instance.stop = stop
			s.workers[key] = append(s.workers[key], instance)
		}
	}
	return nil
}

func (s *Service) workerAlive(ctx context.Context, instance workerInstance) bool {
	rt, ok := s.opts.Runtime.(interface {
		ContainerRunning(context.Context, string) (bool, error)
	})
	if !ok {
		return true
	}
	for _, name := range instance.names {
		if running, err := rt.ContainerRunning(ctx, name); err == nil && !running {
			return false
		}
	}
	return true
}

func (s *Service) stopWorkers(ctx context.Context, name string) {
	for key, instances := range s.workers {
		if name == "" || strings.HasPrefix(key, name+"/revisions/") {
			for _, inst := range instances {
				inst.stop(ctx)
			}
			delete(s.workers, key)
		}
	}
}

func listWorkers(db *sql.DB, prefix string) ([]*runpb.WorkerPool, error) {
	rows, err := db.Query(`SELECT spec FROM run_worker_pools WHERE name LIKE ? ORDER BY name`, prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pools []*runpb.WorkerPool
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		p := &runpb.WorkerPool{}
		if err := protojson.Unmarshal([]byte(data), p); err != nil {
			return nil, err
		}
		pools = append(pools, p)
	}
	return pools, rows.Err()
}

func (s *Service) tickWorkers(ctx context.Context) {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	dbs := make([]*sql.DB, 0, len(s.dbs))
	for _, db := range s.dbs {
		dbs = append(dbs, db)
	}
	s.mu.Unlock()
	for _, db := range dbs {
		pools, _ := listWorkers(db, "")
		for _, p := range pools {
			n, err := workerName(p.Name)
			if err == nil {
				_ = s.reconcileWorker(ctx, db, n, p)
			}
		}
	}
}

func (s *Service) GetWorkerPool(_ context.Context, r *runpb.GetWorkerPoolRequest) (*runpb.WorkerPool, error) {
	n, err := workerName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	return loadWorker(db, r.Name)
}

func (s *Service) ListWorkerPools(_ context.Context, r *runpb.ListWorkerPoolsRequest) (*runpb.ListWorkerPoolsResponse, error) {
	project, _, err := parseParent(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	pools, err := listWorkers(db, r.Parent+"/workerPools/")
	if err != nil {
		return nil, err
	}
	res := &runpb.ListWorkerPoolsResponse{}
	for _, p := range pools {
		if p.Name > r.GetPageToken() {
			res.WorkerPools = append(res.WorkerPools, p)
		}
	}
	if size := int(r.GetPageSize()); size > 0 && len(res.WorkerPools) > size {
		res.WorkerPools = res.WorkerPools[:size]
		res.NextPageToken = res.WorkerPools[size-1].Name
	}
	return res, nil
}

func (s *Service) DeleteWorkerPool(ctx context.Context, r *runpb.DeleteWorkerPoolRequest) (*longrunningpb.Operation, error) {
	n, err := workerName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	p, err := loadWorker(db, r.Name)
	if err != nil {
		return nil, err
	}
	parent, _, _ := strings.Cut(r.Name, "/workerPools/")
	if r.GetEtag() != "" && r.GetEtag() != p.Etag {
		return nil, status.Error(codes.Aborted, "The worker pool has changed since you read it.")
	}
	if r.GetValidateOnly() {
		return validatedWorkerOp(parent, p)
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM run_worker_pools WHERE name = ?`, p.Name); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM run_revisions WHERE service = ?`, p.Name); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM iam_policies WHERE resource = ?`, p.Name); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.stopWorkers(context.WithoutCancel(ctx), p.Name)
	p.DeleteTime = timestamppb.New(s.opts.Now())
	return s.finishWorkerOp(db, parent, p)
}

func (s *Service) deleteWorkerRevision(resource string, r *runpb.DeleteRevisionRequest) (*longrunningpb.Operation, error) {
	n, err := workerName(resource)
	if err != nil {
		return nil, err
	}
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	p, err := loadWorker(db, resource)
	if err != nil {
		return nil, err
	}
	rev, err := revisionLocked(db, r.Name)
	if err != nil {
		return nil, err
	}
	if r.GetEtag() != "" && r.GetEtag() != rev.Etag {
		return nil, status.Error(codes.Aborted, "The revision has changed since it was read.")
	}
	active := r.Name == p.LatestReadyRevision
	for _, split := range p.InstanceSplitStatuses {
		active = active || split.Revision == shortRevision(r.Name)
	}
	if active {
		return nil, status.Error(codes.FailedPrecondition, "The worker pool uses this revision.")
	}
	parent, _, _ := strings.Cut(resource, "/workerPools/")
	if r.GetValidateOnly() {
		md, _ := anypb.New(rev)
		return &longrunningpb.Operation{Name: parent + "/operations/validate", Done: true,
			Metadata: md, Result: &longrunningpb.Operation_Response{Response: md}}, nil
	}
	if _, err := db.Exec(`DELETE FROM run_revisions WHERE name = ?`, r.Name); err != nil {
		return nil, err
	}
	op, err := s.jobOpLocked(db, parent, rev)
	if err != nil {
		return nil, err
	}
	return op, s.FinishLocked(db, op, rev, nil)
}
