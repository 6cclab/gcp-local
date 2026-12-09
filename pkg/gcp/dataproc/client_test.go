package dataproc

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dataproc "cloud.google.com/go/dataproc/v2/apiv1"
	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	opb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

const testProject = "my-project"
const testRegion = "europe-west1"
const testParent = "projects/" + testProject + "/locations/" + testRegion

type fakeSpark struct {
	started    chan struct{}
	ready      chan struct{}
	executions chan *fakeExecution
}

func (r *fakeSpark) Start(ctx context.Context, _ *pb.Cluster, _ int) error {
	r.started <- struct{}{}
	select {
	case <-r.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (*fakeSpark) Resize(context.Context, *pb.Cluster, int, int) error { return nil }
func (*fakeSpark) Stop(context.Context, string) error                  { return nil }
func (r *fakeSpark) Prepare(ctx context.Context, _, _ string, _ *pb.Cluster, _ Workload) (Execution, error) {
	exec := &fakeExecution{running: make(chan struct{}), release: make(chan struct{})}
	select {
	case r.executions <- exec:
		return exec, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type fakeExecution struct{ running, release chan struct{} }

func (*fakeExecution) Close() {}
func (e *fakeExecution) Run(ctx context.Context, w io.Writer) error {
	if _, err := io.WriteString(w, "before completion\n"); err != nil {
		return err
	}
	close(e.running)
	select {
	case <-e.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func must[T any](t *testing.T, value T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// result lets tests pass a Go client's two return values to a test assertion.
func result[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T { return must(t, value, err) }
}

func testStorage(t *testing.T, dir string) *storage.Service {
	t.Helper()
	store := result(storage.Open(dir, nil))(t)
	t.Cleanup(func() { store.Close() })
	return store
}

func testServer(t *testing.T, s *Service) *httptest.Server {
	t.Helper()
	h := result(s.Handler())(t)
	server := httptest.NewUnstartedServer(h)
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetHTTP1(true)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	t.Cleanup(server.Close)
	return server
}

func singleCluster() *pb.CreateClusterRequest {
	return &pb.CreateClusterRequest{ProjectId: testProject, Region: testRegion, Cluster: &pb.Cluster{
		ClusterName: "spark", Config: &pb.ClusterConfig{
			SoftwareConfig: &pb.SoftwareConfig{Properties: map[string]string{"dataproc:dataproc.allow.zero.workers": "true"}},
		},
	}}
}

func waitResult[T proto.Message](t *testing.T, ctx context.Context, s *Service, name string, out T) T {
	t.Helper()
	op := result(s.WaitOperation(ctx, &opb.WaitOperationRequest{Name: name, Timeout: durationpb.New(3 * time.Minute)}))(t)
	if !op.Done || op.GetError() != nil {
		t.Fatalf("operation %s: %v", name, op)
	}
	if err := anypb.UnmarshalTo(op.GetResponse(), out, proto.UnmarshalOptions{}); err != nil {
		t.Fatal(err)
	}
	return out
}

func receive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}

func readOutput(t *testing.T, store *storage.Service, uri string) string {
	t.Helper()
	bucket, object, err := gsPath(uri)
	if err != nil {
		t.Fatal(err)
	}
	reader, _, err := store.ReadObject(bucket, object, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	return string(result(io.ReadAll(reader))(t))
}

func TestClients(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	store := testStorage(t, dir)
	runtime := &fakeSpark{started: make(chan struct{}, 1), ready: make(chan struct{}), executions: make(chan *fakeExecution)}
	var ids atomic.Int64
	var seconds atomic.Int64
	s := Open(dir, Options{Runtime: runtime, Storage: store, MaxWorkers: 2, ID: func() string { return fmt.Sprintf("id-%d", ids.Add(1)) },
		Now: func() time.Time { return time.Unix(1_800_000_000+seconds.Load(), 0) }})
	t.Cleanup(func() { s.Close() })
	server := testServer(t, s)
	opts := []option.ClientOption{option.WithEndpoint(server.URL), option.WithoutAuthentication()}
	clustersClient := result(dataproc.NewClusterControllerRESTClient(ctx, opts...))(t)
	defer clustersClient.Close()
	jobsClient := result(dataproc.NewJobControllerClient(ctx, option.WithEndpoint(strings.TrimPrefix(server.URL, "http://")), option.WithoutAuthentication(), option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))))(t)
	defer jobsClient.Close()
	batchesClient := result(dataproc.NewBatchControllerRESTClient(ctx, opts...))(t)
	defer batchesClient.Close()

	clusterReq := &pb.GetClusterRequest{ProjectId: testProject, Region: testRegion, ClusterName: "spark"}
	create := result(clustersClient.CreateCluster(ctx, singleCluster()))(t)
	receive(t, ctx, runtime.started)
	if c := result(clustersClient.GetCluster(ctx, clusterReq))(t); c.Status.State != pb.ClusterStatus_CREATING {
		t.Fatal(c)
	}
	seconds.Add(1)
	close(runtime.ready)
	c := waitResult(t, ctx, s, create.Name(), new(pb.Cluster))
	if c.Status.State != pb.ClusterStatus_RUNNING || len(c.StatusHistory) != 1 || c.Config.ConfigBucket == "" || c.Config.TempBucket == "" || c.Status.StateStartTime.AsTime().Unix() != 1_800_000_001 {
		t.Fatal(c)
	}
	update := result(clustersClient.UpdateCluster(ctx, &pb.UpdateClusterRequest{ProjectId: testProject, Region: testRegion, ClusterName: "spark", Cluster: &pb.Cluster{Labels: map[string]string{"team": "data"}, Config: &pb.ClusterConfig{WorkerConfig: &pb.InstanceGroupConfig{NumInstances: 1}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels", "config.worker_config.num_instances"}}}))(t)
	c = waitResult(t, ctx, s, update.Name(), new(pb.Cluster))
	if workerCount(c) != 1 || c.GetLabels()["team"] != "data" || c.StatusHistory[2].State != pb.ClusterStatus_UPDATING {
		t.Fatal(c)
	}
	matched := clustersClient.ListClusters(ctx, &pb.ListClustersRequest{ProjectId: testProject, Region: testRegion, Filter: "status.state=ACTIVE AND labels.team=data"})
	if found := result(matched.Next())(t); found.ClusterUuid != c.ClusterUuid {
		t.Fatal(found)
	}

	jobRequest := &pb.SubmitJobRequest{ProjectId: testProject, Region: testRegion, RequestId: "fake-job", Job: &pb.Job{
		Placement:  &pb.JobPlacement{ClusterName: "spark"},
		TypeJob:    &pb.Job_PysparkJob{PysparkJob: &pb.PySparkJob{MainPythonFileUri: "gs://input/words.py"}},
		Scheduling: &pb.JobScheduling{MaxFailuresPerHour: 2},
	}}
	j := result(jobsClient.SubmitJob(ctx, jobRequest))(t)
	if j.Status.State != pb.JobStatus_PENDING {
		t.Fatal(j)
	}
	jobOp := result(jobsClient.SubmitJobAsOperation(ctx, jobRequest))(t)
	exec := receive(t, ctx, runtime.executions)
	receive(t, ctx, exec.running)
	jobReq := &pb.GetJobRequest{ProjectId: testProject, Region: testRegion, JobId: j.GetReference().GetJobId()}
	j = result(jobsClient.GetJob(ctx, jobReq))(t)
	if j.Status.State != pb.JobStatus_RUNNING || len(j.StatusHistory) != 2 || j.StatusHistory[1].State != pb.JobStatus_SETUP_DONE {
		t.Fatal(j)
	}
	if output := readOutput(t, store, j.DriverOutputResourceUri+".000000000"); output != "before completion\n" {
		t.Fatal(output)
	}
	close(exec.release)
	j = waitResult(t, ctx, s, jobOp.Name(), new(pb.Job))
	if j.Status.State != pb.JobStatus_DONE || !j.Done || j.Scheduling.MaxFailuresPerHour != 2 {
		t.Fatal(j)
	}
	jobRequest.RequestId = "cancel-job"
	cancelledJob := result(jobsClient.SubmitJob(ctx, jobRequest))(t)
	cancelledOp := result(jobsClient.SubmitJobAsOperation(ctx, jobRequest))(t)
	exec = receive(t, ctx, runtime.executions)
	receive(t, ctx, exec.running)
	id := cancelledJob.GetReference().GetJobId()
	cancelledJob = result(jobsClient.CancelJob(ctx, &pb.CancelJobRequest{ProjectId: testProject, Region: testRegion, JobId: id}))(t)
	if cancelledJob.Status.State != pb.JobStatus_CANCEL_PENDING {
		t.Fatal(cancelledJob)
	}
	op := result(s.WaitOperation(ctx, &opb.WaitOperationRequest{Name: cancelledOp.Name()}))(t)
	if op.GetError().GetCode() != int32(codes.Canceled) {
		t.Fatal(op)
	}
	cancelledJob = result(jobsClient.GetJob(ctx, &pb.GetJobRequest{ProjectId: testProject, Region: testRegion, JobId: id}))(t)
	if cancelledJob.Status.State != pb.JobStatus_CANCELLED || !cancelledJob.Done {
		t.Fatal(cancelledJob)
	}
	if err := jobsClient.DeleteJob(ctx, &pb.DeleteJobRequest{ProjectId: testProject, Region: testRegion, JobId: id}); err != nil {
		t.Fatal(err)
	}

	jobRequest.Job.TypeJob = &pb.Job_HadoopJob{HadoopJob: &pb.HadoopJob{}}
	if _, err := jobsClient.SubmitJob(ctx, jobRequest); err == nil || !strings.Contains(err.Error(), "not emulated") {
		t.Fatal(err)
	}

	batchReq := &pb.CreateBatchRequest{Parent: testParent, BatchId: "test-batch", Batch: &pb.Batch{
		BatchConfig: &pb.Batch_SparkSqlBatch{SparkSqlBatch: &pb.SparkSqlBatch{QueryFileUri: "gs://input/check.sql"}},
	}}
	batchOp := result(batchesClient.CreateBatch(ctx, batchReq))(t)
	exec = receive(t, ctx, runtime.executions)
	receive(t, ctx, exec.running)
	batchName := testParent + "/batches/test-batch"
	b := result(batchesClient.GetBatch(ctx, &pb.GetBatchRequest{Name: batchName}))(t)
	if b.State != pb.Batch_RUNNING {
		t.Fatal(b)
	}
	close(exec.release)
	b = waitResult(t, ctx, s, batchOp.Name(), new(pb.Batch))
	if b.State != pb.Batch_SUCCEEDED || !strings.Contains(readOutput(t, store, b.RuntimeInfo.OutputUri), "before completion") {
		t.Fatal(b)
	}

	batchReq.BatchId = "cancel-batch"
	batchOp = result(batchesClient.CreateBatch(ctx, batchReq))(t)
	exec = receive(t, ctx, runtime.executions)
	receive(t, ctx, exec.running)
	if err := batchesClient.CancelOperation(ctx, &opb.CancelOperationRequest{Name: batchOp.Name()}); err != nil {
		t.Fatal(err)
	}
	op = result(s.WaitOperation(ctx, &opb.WaitOperationRequest{Name: batchOp.Name()}))(t)
	if op.GetError().GetCode() != int32(codes.Canceled) {
		t.Fatal(op)
	}
	batchName = testParent + "/batches/cancel-batch"
	b = result(batchesClient.GetBatch(ctx, &pb.GetBatchRequest{Name: batchName}))(t)
	if b.State != pb.Batch_CANCELLED || b.StateHistory[len(b.StateHistory)-1].State != pb.Batch_CANCELLING {
		t.Fatal(b)
	}
	if err := batchesClient.DeleteBatch(ctx, &pb.DeleteBatchRequest{Name: batchName}); err != nil {
		t.Fatal(err)
	}

	stopped := result(clustersClient.StopCluster(ctx, &pb.StopClusterRequest{ProjectId: testProject, Region: testRegion, ClusterName: "spark"}))(t)
	c = waitResult(t, ctx, s, stopped.Name(), new(pb.Cluster))
	if c.Status.State != pb.ClusterStatus_STOPPED || c.StatusHistory[len(c.StatusHistory)-1].State != pb.ClusterStatus_STOPPING {
		t.Fatal(c)
	}
	started := result(clustersClient.StartCluster(ctx, &pb.StartClusterRequest{ProjectId: testProject, Region: testRegion, ClusterName: "spark"}))(t)
	if c = waitResult(t, ctx, s, started.Name(), new(pb.Cluster)); c.Status.State != pb.ClusterStatus_RUNNING {
		t.Fatal(c)
	}
	diagnose := result(clustersClient.DiagnoseCluster(ctx, &pb.DiagnoseClusterRequest{ProjectId: testProject, Region: testRegion, ClusterName: "spark"}))(t)
	report := waitResult(t, ctx, s, diagnose.Name(), new(pb.DiagnoseClusterResults))
	if !strings.Contains(readOutput(t, store, report.OutputUri), "State: RUNNING") {
		t.Fatal(report)
	}
	deleted := result(clustersClient.DeleteCluster(ctx, &pb.DeleteClusterRequest{ProjectId: testProject, Region: testRegion, ClusterName: "spark"}))(t)
	waitResult(t, ctx, s, deleted.Name(), new(emptypb.Empty))
	if _, err := clustersClient.GetCluster(ctx, clusterReq); err == nil {
		t.Fatal("cluster still exists")
	}
}
