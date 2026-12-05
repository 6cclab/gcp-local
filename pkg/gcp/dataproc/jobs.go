package dataproc

import (
	"context"
	"database/sql"
	"strings"
	"time"

	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	opb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const jobs = "jobs"

func (s *Service) jobState(job *pb.Job, state pb.JobStatus_State, details string) {
	if job.Status != nil {
		job.StatusHistory = append(job.StatusHistory, job.Status)
	}
	job.Status = &pb.JobStatus{State: state, Details: details, StateStartTime: now(s)}
	job.Done = jobDone(state)
}

func jobDone(state pb.JobStatus_State) bool {
	return state == pb.JobStatus_DONE || state == pb.JobStatus_ERROR || state == pb.JobStatus_CANCELLED
}

func jobKey(project, region, id string) (string, error) {
	base, err := parent(project, region, false)
	if err != nil {
		return "", err
	}
	return resource(base, jobs, id)
}

func (s *Service) SubmitJob(_ context.Context, r *pb.SubmitJobRequest) (*pb.Job, error) {
	job, _, err := s.submit(r)
	return job, err
}

func (s *Service) SubmitJobAsOperation(_ context.Context, r *pb.SubmitJobRequest) (*opb.Operation, error) {
	_, op, err := s.submit(r)
	return op, err
}

func (s *Service) submit(r *pb.SubmitJobRequest) (*pb.Job, *opb.Operation, error) {
	input := proto.CloneOf(r.GetJob())
	if input == nil {
		return nil, nil, invalid("Job is required.")
	}
	work, err := jobWorkload(input)
	if err != nil {
		return nil, nil, err
	}
	base, err := parent(r.GetProjectId(), r.GetRegion(), false)
	if err != nil {
		return nil, nil, err
	}
	clusterName, err := resource(base, clusters, input.GetPlacement().GetClusterName())
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(r.GetProjectId())
	if err != nil {
		return nil, nil, err
	}
	key := requestKey(base, "submitJob", r.GetRequestId())
	if target, err := requestTarget(db, key); err != nil || target != "" {
		if err != nil {
			return nil, nil, err
		}
		jobName, opName, _ := strings.Cut(target, " ")
		job := new(pb.Job)
		if err := get(db, jobs, jobName, job); err != nil {
			return nil, nil, err
		}
		op, err := operationByName(db, opName)
		return job, op, err
	}
	c := new(pb.Cluster)
	if err := get(db, clusters, clusterName, c); err != nil {
		return nil, nil, err
	}
	if err := requireCluster(c, pb.ClusterStatus_RUNNING); err != nil {
		return nil, nil, err
	}
	if input.Reference == nil {
		input.Reference = &pb.JobReference{}
	}
	if input.Reference.ProjectId != "" && input.Reference.ProjectId != r.GetProjectId() {
		return nil, nil, invalid("Job project must match the request project.")
	}
	input.Reference.ProjectId = r.GetProjectId()
	input.JobUuid = s.opts.ID()
	if input.Reference.JobId == "" {
		input.Reference.JobId = input.JobUuid
	}
	id := input.Reference.JobId
	name, err := resource(base, jobs, id)
	if err != nil {
		return nil, nil, err
	}
	if err := get(db, jobs, name, new(pb.Job)); status.Code(err) != codes.NotFound {
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, status.Errorf(codes.AlreadyExists, "Job %s already exists.", id)
	}
	input.Placement.ClusterUuid = c.ClusterUuid
	input.DriverOutputResourceUri = "gs://" + c.Config.ConfigBucket + "/google-cloud-dataproc-metainfo/" + c.ClusterUuid + "/jobs/" + id + "/driveroutput"
	input.Status, input.StatusHistory = nil, nil
	s.jobState(input, pb.JobStatus_PENDING, "")
	meta := &pb.JobMetadata{JobId: id, Status: input.Status, StartTime: input.Status.StateStartTime, OperationType: "SUBMIT"}
	op, err := s.operation(base, meta)
	if err != nil {
		return nil, nil, err
	}
	if err := transaction(db, func(tx *sql.Tx) error {
		if err := save(tx, jobs, name, input); err != nil {
			return err
		}
		if err := s.SaveLocked(tx, op); err != nil {
			return err
		}
		return saveRequest(tx, key, name+" "+op.Name)
	}); err != nil {
		return nil, nil, err
	}
	initial := proto.CloneOf(op)
	job := proto.CloneOf(input)
	s.launch(name, func(ctx context.Context) {
		transition := func(state pb.JobStatus_State) func() error {
			return func() error {
				s.mu.Lock()
				defer s.mu.Unlock()
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := get(db, jobs, name, job); err != nil {
					return err
				}
				s.jobState(job, state, "")
				meta.Status = job.Status
				if err := op.Metadata.MarshalFrom(meta); err != nil {
					return err
				}
				return transaction(db, func(tx *sql.Tx) error {
					if err := save(tx, jobs, name, job); err != nil {
						return err
					}
					return s.SaveLocked(tx, op)
				})
			}
		}
		err := s.run(ctx, input.Reference.ProjectId, input.JobUuid, c, work, input.DriverOutputResourceUri+".000000000", transition(pb.JobStatus_SETUP_DONE), transition(pb.JobStatus_RUNNING))
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.active, name)
		if loadErr := get(db, jobs, name, job); loadErr != nil {
			s.finish(db, op, nil, loadErr)
			return
		}
		state, detail := pb.JobStatus_DONE, ""
		if ctx.Err() != nil {
			state, detail, err = pb.JobStatus_CANCELLED, ctx.Err().Error(), ctx.Err()
		} else if err != nil {
			state, detail = pb.JobStatus_ERROR, err.Error()
		}
		s.jobState(job, state, detail)
		if saveErr := save(db, jobs, name, job); saveErr != nil {
			err = saveErr
		}
		meta.Status = job.Status
		_ = op.Metadata.MarshalFrom(meta)
		s.finish(db, op, job, err)
	})
	return input, initial, nil
}

func (s *Service) GetJob(_ context.Context, r *pb.GetJobRequest) (*pb.Job, error) {
	name, err := jobKey(r.GetProjectId(), r.GetRegion(), r.GetJobId())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(r.GetProjectId())
	if err != nil {
		return nil, err
	}
	j := new(pb.Job)
	return j, get(db, jobs, name, j)
}

func (s *Service) ListJobs(_ context.Context, r *pb.ListJobsRequest) (*pb.ListJobsResponse, error) {
	base, err := parent(r.GetProjectId(), r.GetRegion(), true)
	if err != nil {
		return nil, err
	}
	f, err := parseFilter(r.GetFilter(), "status.state", "insertTime")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(r.GetProjectId())
	if err != nil {
		return nil, err
	}
	items, err := list(db, jobs, base, func() *pb.Job { return new(pb.Job) }, func(j *pb.Job) bool {
		if r.GetClusterName() != "" && j.GetPlacement().GetClusterName() != r.GetClusterName() {
			return false
		}
		state := "ACTIVE"
		if j.Done {
			state = "NON_ACTIVE"
		}
		if len(f) == 0 && r.GetJobStateMatcher() != pb.ListJobsRequest_ALL && r.GetJobStateMatcher().String() != state {
			return false
		}
		t := j.GetStatus().GetStateStartTime()
		if len(j.StatusHistory) > 0 {
			t = j.StatusHistory[0].GetStateStartTime()
		}
		return f.matches(j.Labels, map[string]string{"status.state": state, "insertTime": t.AsTime().Format(time.RFC3339Nano)})
	})
	if err != nil {
		return nil, err
	}
	items, next, err := page(items, r.GetPageSize(), r.GetPageToken())
	return &pb.ListJobsResponse{Jobs: items, NextPageToken: next}, err
}

func (s *Service) UpdateJob(_ context.Context, r *pb.UpdateJobRequest) (*pb.Job, error) {
	name, err := jobKey(r.GetProjectId(), r.GetRegion(), r.GetJobId())
	if err != nil {
		return nil, err
	}
	if paths := r.GetUpdateMask().GetPaths(); len(paths) != 1 || paths[0] != "labels" || r.GetJob() == nil {
		return nil, invalid("Only job labels can be updated.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(r.GetProjectId())
	if err != nil {
		return nil, err
	}
	j := new(pb.Job)
	if err := get(db, jobs, name, j); err != nil {
		return nil, err
	}
	j.Labels = r.GetJob().GetLabels()
	return j, save(db, jobs, name, j)
}

func (s *Service) CancelJob(_ context.Context, r *pb.CancelJobRequest) (*pb.Job, error) {
	name, err := jobKey(r.GetProjectId(), r.GetRegion(), r.GetJobId())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(r.GetProjectId())
	if err != nil {
		return nil, err
	}
	j := new(pb.Job)
	if err := get(db, jobs, name, j); err != nil {
		return nil, err
	}
	if cancel := s.active[name]; cancel != nil && j.GetStatus().GetState() != pb.JobStatus_CANCEL_PENDING {
		s.jobState(j, pb.JobStatus_CANCEL_PENDING, "")
		if err := save(db, jobs, name, j); err != nil {
			return nil, err
		}
		cancel()
	}
	return j, nil
}

func (s *Service) DeleteJob(_ context.Context, r *pb.DeleteJobRequest) (*emptypb.Empty, error) {
	name, err := jobKey(r.GetProjectId(), r.GetRegion(), r.GetJobId())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(r.GetProjectId())
	if err != nil {
		return nil, err
	}
	j := new(pb.Job)
	if err := get(db, jobs, name, j); err != nil {
		return nil, err
	}
	if !j.Done {
		return nil, status.Error(codes.FailedPrecondition, "Only completed jobs can be deleted.")
	}
	return &emptypb.Empty{}, remove(db, jobs, name)
}
