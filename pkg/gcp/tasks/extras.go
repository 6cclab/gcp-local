package tasks

// What Cloud Tasks does beyond queues and single tasks: the seven-day wait
// before a deleted queue's name can be used again, batch operations, the CMEK
// configuration, and the task log.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	rpccode "google.golang.org/genproto/googleapis/rpc/code"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/kms"
)

// ---- Deleted queue names ----

// checkQueueNameFreeLocked refuses a queue name deleted in the last seven
// days, as Cloud Tasks does. Callers hold s.mu.
func (s *Service) checkQueueNameFreeLocked(n queueName) error {
	db, err := s.db(n.Project)
	if err != nil {
		return err
	}
	var until int64
	if db.QueryRow(`SELECT until FROM tasks_tombstones WHERE name = ?`, n.String()).Scan(&until) == nil && until > s.now().Unix() {
		return status.Errorf(codes.FailedPrecondition, "The queue cannot be created because a queue with this name existed in the last 7 days. "+
			"Use another name, or wait until %s. (queue %s)", time.Unix(until, 0).UTC().Format(time.RFC3339), n)
	}
	return nil
}

// ---- Batch operations ----

func (s *Service) newOperation(project, location string, meta *anypb.Any) *longrunningpb.Operation {
	return &longrunningpb.Operation{Name: "projects/" + project + "/locations/" + location + "/operations/" + rand.Text(), Metadata: meta}
}

// batchState is the state of a batch that ran: all requests worked, some
// did, or none did.
func batchState(failed, total int) (ok, failedState, partial bool) {
	return failed == 0, failed == total && total > 0, failed > 0 && failed < total
}

// BatchCreateTasks creates the tasks of each request. Every request is tried
// on its own: the metadata lists the ones that failed by position, and the
// response lists the tasks created. The operation is done when this returns.
func (s *Service) BatchCreateTasks(_ context.Context, r *cloudtaskspb.BatchCreateTasksRequest) (*longrunningpb.Operation, error) {
	if len(r.GetRequests()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The request needs at least one task request.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.queueFor(r.GetParent()); err != nil {
		return nil, err
	}
	n, _ := parseQueueName(r.GetParent())
	meta := &cloudtaskspb.BatchCreateTasksMetadata{StartTime: timestamppb.New(s.now()), FailedRequests: map[int32]*statuspb.Status{}}
	resp := &cloudtaskspb.BatchCreateTasksResponse{}
	var firstErr error
	for i, cr := range r.GetRequests() {
		if cr.GetParent() == "" {
			cr.Parent = r.GetParent()
		}
		var t *cloudtaskspb.Task
		var err error
		if cr.GetParent() != r.GetParent() {
			err = status.Errorf(codes.InvalidArgument, "The request's parent %s isn't the batch's parent %s.", cr.GetParent(), r.GetParent())
		} else {
			t, err = s.createTaskLocked(cr)
		}
		if err != nil {
			meta.FailedRequests[int32(i)] = status.Convert(err).Proto()
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		resp.Tasks = append(resp.Tasks, t)
	}
	meta.EndTime = timestamppb.New(s.now())
	ok, allFailed, _ := batchState(len(meta.FailedRequests), len(r.GetRequests()))
	switch {
	case ok:
		meta.State = cloudtaskspb.BatchCreateTasksMetadata_SUCCEEDED
	case allFailed:
		meta.State = cloudtaskspb.BatchCreateTasksMetadata_FAILED
	default:
		meta.State = cloudtaskspb.BatchCreateTasksMetadata_PARTIALLY_SUCCEEDED
	}
	return s.finishBatch(n, meta, resp, firstErr, allFailed)
}

// BatchDeleteTasks deletes the named tasks, each on its own, like
// BatchCreateTasks.
func (s *Service) BatchDeleteTasks(_ context.Context, r *cloudtaskspb.BatchDeleteTasksRequest) (*longrunningpb.Operation, error) {
	if len(r.GetNames()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The request needs at least one task name.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	qs, err := s.queueFor(r.GetParent())
	if err != nil {
		return nil, err
	}
	meta := &cloudtaskspb.BatchDeleteTasksMetadata{StartTime: timestamppb.New(s.now()), FailedRequests: map[int32]*statuspb.Status{}}
	var firstErr error
	for i, name := range r.GetNames() {
		q, id, err := parseTaskName(name)
		if err == nil && q.String() != r.GetParent() {
			err = status.Errorf(codes.InvalidArgument, "The task %s isn't in the queue %s.", name, r.GetParent())
		}
		if err == nil {
			if _, ok := qs.tasks[id]; !ok {
				err = status.Errorf(codes.NotFound, "Requested entity was not found. (task %s)", name)
			} else {
				err = s.removeTaskLocked(qs, id)
			}
		}
		if err != nil {
			meta.FailedRequests[int32(i)] = status.Convert(err).Proto()
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	meta.EndTime = timestamppb.New(s.now())
	ok, allFailed, _ := batchState(len(meta.FailedRequests), len(r.GetNames()))
	switch {
	case ok:
		meta.State = cloudtaskspb.BatchDeleteTasksMetadata_SUCCEEDED
	case allFailed:
		meta.State = cloudtaskspb.BatchDeleteTasksMetadata_FAILED
	default:
		meta.State = cloudtaskspb.BatchDeleteTasksMetadata_PARTIALLY_SUCCEEDED
	}
	return s.finishBatch(qs.name, meta, &emptypb.Empty{}, firstErr, allFailed)
}

// finishBatch stores a finished batch operation. When every request failed
// the operation ends with the first error.
func (s *Service) finishBatch(n queueName, meta, resp proto.Message, firstErr error, allFailed bool) (*longrunningpb.Operation, error) {
	m, err := anypb.New(meta)
	if err != nil {
		return nil, err
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	op := s.newOperation(n.Project, n.Location, m)
	var failure *status.Status
	if allFailed {
		failure = status.Convert(firstErr)
	}
	if err := s.Store.FinishLocked(db, op, resp, failure); err != nil {
		return nil, err
	}
	return op, nil
}

// ---- CMEK ----

var kmsKeyPattern = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/keyRings/[^/]+/cryptoKeys/[^/]+$`)

func cmekName(name string) (project, location string, err error) {
	parent, ok := strings.CutSuffix(name, "/cmekConfig")
	if !ok {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid CMEK config name %q: use projects/PROJECT_ID/locations/LOCATION/cmekConfig.", name)
	}
	return parseParent(parent)
}

func (s *Service) GetCmekConfig(_ context.Context, r *cloudtaskspb.GetCmekConfigRequest) (*cloudtaskspb.CmekConfig, error) {
	project, _, err := cmekName(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cmekLocked(project, r.GetName())
}

func (s *Service) cmekLocked(project, name string) (*cloudtaskspb.CmekConfig, error) {
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	cfg := &cloudtaskspb.CmekConfig{Name: name}
	var spec string
	switch err := db.QueryRow(`SELECT spec FROM tasks_cmek WHERE name = ?`, name).Scan(&spec); {
	case err == nil:
		if err := protojson.Unmarshal([]byte(spec), cfg); err != nil {
			return nil, err
		}
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	return cfg, nil
}

// UpdateCmekConfig sets the Cloud KMS key for a location's queues and tasks,
// or turns CMEK off with an empty key. The key must exist in gcp-local's
// Cloud KMS and be able to encrypt: an encryption key with an enabled primary
// version. The key is stored and reported back; gcp-local doesn't encrypt
// stored tasks with it.
func (s *Service) UpdateCmekConfig(_ context.Context, r *cloudtaskspb.UpdateCmekConfigRequest) (*cloudtaskspb.CmekConfig, error) {
	in := r.GetCmekConfig()
	project, _, err := cmekName(in.GetName())
	if err != nil {
		return nil, err
	}
	if key := in.GetKmsKey(); key != "" {
		if !kmsKeyPattern.MatchString(key) {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid kms_key %q: use projects/PROJECT_ID/locations/LOCATION/keyRings/KEY_RING_ID/cryptoKeys/KEY_ID.", key)
		}
		if s.keys != nil {
			if _, err := s.keys.CheckKey(key, ""); err != nil {
				return nil, keyError(key, err)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	cfg := &cloudtaskspb.CmekConfig{Name: in.GetName(), KmsKey: in.GetKmsKey()}
	data, err := protojson.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`INSERT INTO tasks_cmek (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, cfg.Name, string(data)); err != nil {
		return nil, err
	}
	return cfg, nil
}

func keyError(key string, err error) error {
	switch {
	case errors.Is(err, kms.ErrKeyNotFound):
		return status.Errorf(codes.NotFound, "The Cloud KMS key %s doesn't exist, or isn't an encryption key.", key)
	case errors.Is(err, kms.ErrKeyDisabled):
		return status.Errorf(codes.FailedPrecondition, "The Cloud KMS key %s isn't enabled: it needs an enabled primary version.", key)
	}
	return status.Errorf(codes.FailedPrecondition, "The Cloud KMS key %s can't be used: %v.", key, err)
}

// ---- Task log ----

const taskLogID = "cloudtasks.googleapis.com%2Ftask_operations_log"

// shouldLog decides whether an attempt of a task in qs is logged: its queue's
// sampling ratio is the chance.
func (s *Service) shouldLog(qs *queueState) bool {
	ratio := qs.q.GetStackdriverLoggingConfig().GetSamplingRatio()
	return s.logs != nil && ratio > 0 && (ratio >= 1 || s.sample() < ratio)
}

// logAttempt writes a task log entry: kind is "attemptDispatchLog" or
// "attemptResponseLog".
func (s *Service) logAttempt(qs *queueState, ts *taskState, kind string, st *statuspb.Status, retryAt time.Time, req attemptRequest) {
	t := ts.t
	body := map[string]any{
		"dispatchCount": float64(t.GetDispatchCount()),
		"maxAttempts":   float64(qs.q.GetRetryConfig().GetMaxAttempts()),
		"responseCount": float64(t.GetResponseCount()),
		"scheduleTime":  t.GetScheduleTime().AsTime().UTC().Format(time.RFC3339Nano),
		"targetAddress": req.method + " " + req.url,
		"targetType":    "HTTP",
	}
	severity := ltype.LogSeverity_INFO
	if kind == "attemptResponseLog" {
		body["status"] = rpccode.Code(st.GetCode()).String()
		if st.GetCode() != 0 {
			severity = ltype.LogSeverity_ERROR
			body["statusMessage"] = st.GetMessage()
		}
		if !retryAt.IsZero() {
			body["retryTime"] = retryAt.UTC().Format(time.RFC3339Nano)
		}
	}
	payload, err := structpb.NewStruct(map[string]any{
		"@type": "type.googleapis.com/google.cloud.tasks.logging.v1.TaskActivityLog",
		"task":  t.GetName(),
		kind:    body,
	})
	if err != nil {
		return
	}
	s.logs.Write(&loggingpb.LogEntry{
		LogName: "projects/" + qs.name.Project + "/logs/" + taskLogID,
		Resource: &monitoredres.MonitoredResource{Type: "cloud_tasks_queue", Labels: map[string]string{
			"project_id": qs.name.Project, "queue_id": qs.name.ID, "target_type": "HTTP", "location": qs.name.Location}},
		Timestamp: timestamppb.New(s.now()),
		Severity:  severity,
		Payload:   &loggingpb.LogEntry_JsonPayload{JsonPayload: payload},
	})
}
