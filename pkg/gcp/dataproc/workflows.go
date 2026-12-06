package dataproc

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	opb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func workflowOrder(jobs []*pb.OrderedJob) ([]int, error) {
	index := make(map[string]int, len(jobs))
	for i, job := range jobs {
		id := job.GetStepId()
		if !idPattern.MatchString(id) {
			return nil, invalid("Invalid workflow step ID %q.", id)
		}
		if _, exists := index[id]; exists {
			return nil, invalid("Duplicate workflow step %q.", id)
		}
		index[id] = i
	}
	var order []int
	state := make([]uint8, len(jobs))
	var visit func(int) error
	visit = func(i int) error {
		switch state[i] {
		case 1:
			return invalid("Workflow contains a dependency cycle at %q.", jobs[i].StepId)
		case 2:
			return nil
		}
		state[i] = 1
		for _, dependency := range jobs[i].PrerequisiteStepIds {
			previous, exists := index[dependency]
			if !exists {
				return invalid("Unknown prerequisite step %q.", dependency)
			}
			if err := visit(previous); err != nil {
				return err
			}
		}
		state[i] = 2
		order = append(order, i)
		return nil
	}
	for i := range jobs {
		if err := visit(i); err != nil {
			return nil, err
		}
	}
	return order, nil
}

func workflowJob(ordered *pb.OrderedJob) *pb.Job {
	job := &pb.Job{Labels: ordered.GetLabels(), Scheduling: ordered.GetScheduling()}
	in, out := ordered.ProtoReflect(), job.ProtoReflect()
	field := in.WhichOneof(in.Descriptor().Oneofs().ByName("job_type"))
	if field != nil {
		out.Set(out.Descriptor().Fields().ByName(field.Name()), in.Get(field))
	}
	return job
}

func (s *Service) InstantiateWorkflowTemplate(ctx context.Context, r *pb.InstantiateWorkflowTemplateRequest) (*opb.Operation, error) {
	t, err := s.GetWorkflowTemplate(ctx, &pb.GetWorkflowTemplateRequest{Name: r.GetName(), Version: r.GetVersion()})
	if err != nil {
		return nil, err
	}
	if len(r.GetParameters()) != 0 {
		return nil, status.Error(codes.Unimplemented, "Workflow template parameters are not emulated.")
	}
	base, _, err := parseName(t.Name, templates)
	if err != nil {
		return nil, err
	}
	return s.instantiateWorkflow(base, r.GetRequestId(), t)
}

func (s *Service) InstantiateInlineWorkflowTemplate(_ context.Context, r *pb.InstantiateInlineWorkflowTemplateRequest) (*opb.Operation, error) {
	base, err := parseParent(r.GetParent(), false)
	if err != nil {
		return nil, err
	}
	return s.instantiateWorkflow(base, r.GetRequestId(), proto.CloneOf(r.GetTemplate()))
}

func (s *Service) instantiateWorkflow(base, request string, t *pb.WorkflowTemplate) (*opb.Operation, error) {
	if len(t.GetParameters()) != 0 {
		return nil, status.Error(codes.Unimplemented, "Workflow template parameters are not emulated.")
	}
	if len(t.GetJobs()) == 0 || t.GetPlacement().GetPlacement() == nil {
		return nil, invalid("Workflow placement and jobs are required.")
	}
	order, err := workflowOrder(t.Jobs)
	if err != nil {
		return nil, err
	}
	meta := &pb.WorkflowMetadata{Template: t.Name, Version: t.Version, StartTime: now(s),
		Graph: &pb.WorkflowGraph{}, State: pb.WorkflowMetadata_PENDING, DagTimeout: t.DagTimeout}
	for _, step := range t.Jobs {
		if _, err := jobWorkload(workflowJob(step)); err != nil {
			return nil, err
		}
		state := pb.WorkflowNode_BLOCKED
		if len(step.PrerequisiteStepIds) == 0 {
			state = pb.WorkflowNode_RUNNABLE
		}
		meta.Graph.Nodes = append(meta.Graph.Nodes, &pb.WorkflowNode{StepId: step.StepId, PrerequisiteStepIds: step.PrerequisiteStepIds, State: state})
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(projectOf(base))
	if err != nil {
		return nil, err
	}
	key := requestKey(base, "instantiateWorkflow/"+t.Name, request)
	if target, err := requestTarget(db, key); err != nil {
		return nil, err
	} else if target != "" {
		return operationByName(db, target)
	}
	op, err := s.operation(base, meta)
	if err != nil {
		return nil, err
	}
	if err := transaction(db, func(tx *sql.Tx) error {
		if err := s.SaveLocked(tx, op); err != nil {
			return err
		}
		return saveRequest(tx, key, op.Name)
	}); err != nil {
		return nil, err
	}
	initial := proto.CloneOf(op)
	s.launch(op.Name, func(ctx context.Context) {
		update := func() error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if err := op.Metadata.MarshalFrom(meta); err != nil {
				return err
			}
			return s.SaveLocked(db, op)
		}
		meta.State = pb.WorkflowMetadata_RUNNING
		err := s.runWorkflow(ctx, base, t, order, meta, update)
		meta.State, meta.EndTime = pb.WorkflowMetadata_DONE, now(s)
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.active, op.Name)
		err = errors.Join(err, op.Metadata.MarshalFrom(meta))
		s.finish(db, op, &emptypb.Empty{}, err)
	})
	return initial, nil
}

func (s *Service) waitWorkflowOperation(ctx context.Context, op *opb.Operation) (*opb.Operation, error) {
	for !op.Done {
		s.mu.Lock()
		next := s.operationChanged
		db, err := s.db(projectOf(op.Name))
		if err == nil {
			op, err = operationByName(db, op.Name)
		}
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if !op.Done {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-next:
			}
		}
	}
	if op.GetError() != nil {
		return op, status.FromProto(op.GetError()).Err()
	}
	return op, nil
}

func (s *Service) runWorkflow(ctx context.Context, base string, t *pb.WorkflowTemplate, order []int, meta *pb.WorkflowMetadata, update func() error) (runErr error) {
	project, region := projectOf(base), regionOf(base)
	if managed := t.Placement.GetManagedCluster(); managed != nil {
		cluster := &pb.Cluster{ClusterName: managed.ClusterName, Config: managed.Config, Labels: managed.Labels}
		op, err := s.CreateCluster(ctx, &pb.CreateClusterRequest{ProjectId: project, Region: region, Cluster: cluster})
		if err != nil {
			return err
		}
		meta.ClusterName = managed.ClusterName
		defer func() {
			cleanup := context.WithoutCancel(ctx)
			op, err := s.DeleteCluster(cleanup, &pb.DeleteClusterRequest{ProjectId: project, Region: region, ClusterName: meta.ClusterName})
			if err == nil {
				err = s.trackWorkflowCluster(cleanup, op, &meta.DeleteCluster, update)
			}
			runErr = errors.Join(runErr, err)
		}()
		if err := s.trackWorkflowCluster(context.WithoutCancel(ctx), op, &meta.CreateCluster, update); err != nil {
			return err
		}
	} else {
		selector := t.Placement.GetClusterSelector()
		resp, err := s.ListClusters(ctx, &pb.ListClustersRequest{ProjectId: project, Region: region, Filter: "status.state=RUNNING", PageSize: 1000})
		if err != nil {
			return err
		}
		for _, cluster := range resp.Clusters {
			match := true
			for k, v := range selector.GetClusterLabels() {
				value, exists := cluster.Labels[k]
				match = match && exists && value == v
			}
			if match {
				meta.ClusterName = cluster.ClusterName
				break
			}
		}
		if meta.ClusterName == "" {
			return status.Error(codes.NotFound, "No running cluster matches the workflow selector.")
		}
	}
	cluster, err := s.GetCluster(ctx, &pb.GetClusterRequest{ProjectId: project, Region: region, ClusterName: meta.ClusterName})
	if err != nil {
		return err
	}
	meta.ClusterUuid = cluster.ClusterUuid
	for _, i := range order {
		if err := ctx.Err(); err != nil {
			return err
		}
		node := meta.Graph.Nodes[i]
		job := workflowJob(t.Jobs[i])
		job.Placement = &pb.JobPlacement{ClusterName: meta.ClusterName}
		submitted, op, err := s.submit(&pb.SubmitJobRequest{ProjectId: project, Region: region, Job: job})
		if err == nil {
			node.JobId, node.State = submitted.Reference.JobId, pb.WorkflowNode_RUNNING
			if err := update(); err != nil {
				return err
			}
			_, err = s.waitWorkflowOperation(ctx, op)
			if ctx.Err() != nil {
				_, _ = s.CancelJob(ctx, &pb.CancelJobRequest{ProjectId: project, Region: region, JobId: node.JobId})
				_, _ = s.waitWorkflowOperation(context.WithoutCancel(ctx), op)
			}
		}
		if err != nil {
			node.State, node.Error = pb.WorkflowNode_FAILED, err.Error()
			return err
		}
		node.State = pb.WorkflowNode_COMPLETED
		if err := update(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) trackWorkflowCluster(ctx context.Context, op *opb.Operation, progress **pb.ClusterOperation, update func() error) error {
	id := op.Name[strings.LastIndex(op.Name, "/")+1:]
	*progress = &pb.ClusterOperation{OperationId: id}
	saveErr := update()
	_, err := s.waitWorkflowOperation(ctx, op)
	(*progress).Done = true
	if err != nil {
		(*progress).Error = err.Error()
	}
	return errors.Join(saveErr, err, update())
}
