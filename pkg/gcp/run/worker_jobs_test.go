package run

import (
	"context"
	"slices"
	"testing"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	runapi "cloud.google.com/go/run/apiv2"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func TestJobSidecarAndExecutionToken(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	g := newGate()
	e.rt.RunFunc = g.run
	j := jobOf("worker")
	j.CreateExecution = &runpb.Job_RunExecutionToken{RunExecutionToken: "initial"}
	template := j.Template.Template
	template.Volumes = []*runpb.Volume{{Name: "scratch", VolumeType: &runpb.Volume_EmptyDir{EmptyDir: &runpb.EmptyDirVolumeSource{}}}}
	mount := &runpb.VolumeMount{Name: "scratch", MountPath: "/scratch"}
	template.Containers[0].DependsOn = []string{"helper"}
	template.Containers[0].VolumeMounts = []*runpb.VolumeMount{mount}
	template.Containers = append(template.Containers, &runpb.Container{Name: "helper", Image: "sidecar", VolumeMounts: []*runpb.VolumeMount{mount}})
	op, err := e.jobs.CreateJob(ctx, &runpb.CreateJobRequest{Parent: parent, JobId: "report", Job: j})
	if err != nil {
		t.Fatal(err)
	}
	main := g.next(t)
	e.rt.Mu.Lock()
	started := slices.Clone(e.rt.Started)
	e.rt.Mu.Unlock()
	if len(started) != 2 || started[1].Image != "sidecar" || main.Network != started[1].Network ||
		len(main.Mounts) != 1 || len(started[1].Mounts) != 1 {
		t.Fatalf("started %v, task %v", started, main)
	}
	for volume, path := range main.Mounts {
		if path != "/scratch" || started[1].Mounts[volume] != path {
			t.Fatalf("task and sidecar mounts differ: %v, %v", main.Mounts, started[1].Mounts)
		}
	}
	pending, err := e.svc.GetOperation(ctx, &longrunningpb.GetOperationRequest{Name: op.Name()})
	if err != nil || pending.Done {
		t.Fatalf("operation while task is running: %v, %v", pending, err)
	}
	close(g.release)
	got, err := op.Poll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !op.Done() {
		e.wait(op.Name())
		got, err = op.Poll(ctx)
	}
	if err != nil || got.GetLatestCreatedExecution().GetName() != parent+"/jobs/report/executions/report-initial" ||
		got.GetLatestCreatedExecution().GetCompletionStatus() != runpb.ExecutionReference_EXECUTION_SUCCEEDED {
		t.Fatalf("completed operation: %v, %v", got, err)
	}
	if names := e.rt.Running(); len(names) != 0 {
		t.Fatalf("sidecars still running: %v", names)
	}
}

type workerTestRuntime struct{ *containerstest.Runtime }

func (r workerTestRuntime) ContainerRunning(_ context.Context, name string) (bool, error) {
	return slices.Contains(r.Running(), name), nil
}

func TestWorkerPoolReconcilesInstances(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	e := newEnvWith(t, func(opts *Options) {
		opts.Now = func() time.Time { return now }
		opts.Runtime = workerTestRuntime{opts.Runtime.(*containerstest.Runtime)}
	})
	client, err := runapi.NewWorkerPoolsRESTClient(ctx, option.WithEndpoint(e.srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	op, err := client.CreateWorkerPool(ctx, &runpb.CreateWorkerPoolRequest{
		Parent: parent, WorkerPoolId: "background",
		WorkerPool: &runpb.WorkerPool{
			Scaling:  &runpb.WorkerPoolScaling{ManualInstanceCount: proto.Int32(3)},
			Template: &runpb.WorkerPoolRevisionTemplate{Containers: []*runpb.Container{{Image: "worker"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := op.Poll(ctx)
	if err != nil || pool.GetLatestReadyRevision() == "" || len(e.rt.Running()) != 3 {
		t.Fatalf("created pool %v: %v; running %v", pool, err, e.rt.Running())
	}
	firstRevision := pool.LatestReadyRevision
	e.rt.Stop(ctx, e.rt.Running()[0])
	now = now.Add(time.Minute)
	e.svc.Tick(ctx)
	if len(e.rt.Running()) != 3 {
		t.Fatalf("worker was not replaced: %v", e.rt.Running())
	}
	pool, err = client.GetWorkerPool(ctx, &runpb.GetWorkerPoolRequest{Name: pool.Name})
	if err != nil {
		t.Fatal(err)
	}
	patch := &runpb.WorkerPool{Name: pool.Name, Template: &runpb.WorkerPoolRevisionTemplate{
		Containers: []*runpb.Container{{Image: "worker:v2"}},
	}, InstanceSplits: []*runpb.InstanceSplit{
		{Type: runpb.InstanceSplitAllocationType_INSTANCE_SPLIT_ALLOCATION_TYPE_REVISION, Revision: shortRevision(firstRevision), Percent: 60},
		{Type: runpb.InstanceSplitAllocationType_INSTANCE_SPLIT_ALLOCATION_TYPE_LATEST, Percent: 40},
	}}
	update, err := client.UpdateWorkerPool(ctx, &runpb.UpdateWorkerPoolRequest{WorkerPool: patch, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"template", "instance_splits"}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := update.Poll(ctx)
	if err != nil || got.GetLatestReadyRevision() == firstRevision ||
		len(e.svc.workers[firstRevision]) != 2 || len(e.svc.workers[got.GetLatestReadyRevision()]) != 1 {
		t.Fatalf("split: %v, %v, %v", got, err, e.rt.Running())
	}
	if rev, err := e.revs.GetRevision(ctx, &runpb.GetRevisionRequest{Name: got.LatestReadyRevision}); err != nil || rev.GetContainers()[0].GetImage() != "worker:v2" {
		t.Fatalf("revision: %v, %v", rev, err)
	}
	for _, started := range e.rt.Started {
		if !started.Unpublished || started.Env["PORT"] != "" || started.Labels["gcp-local.workerPool"] != pool.Name {
			t.Errorf("unexpected worker runtime spec: %+v", started)
		}
	}
	if _, err := client.DeleteWorkerPool(ctx, &runpb.DeleteWorkerPoolRequest{Name: pool.Name}); err != nil || len(e.rt.Running()) != 0 {
		t.Fatalf("delete: %v, running %v", err, e.rt.Running())
	}
}

func TestJobStartTokenOnUpdate(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	g := newGate()
	e.rt.RunFunc = g.run
	job := e.createJob("nightly", jobOf("worker"))
	job.CreateExecution = &runpb.Job_StartExecutionToken{StartExecutionToken: "first"}
	op, err := e.jobs.UpdateJob(ctx, &runpb.UpdateJobRequest{Job: job})
	if err != nil {
		t.Fatal(err)
	}
	g.next(t)
	if done := e.wait(op.Name()); done.GetError() != nil {
		t.Fatal(done.GetError())
	}
	got, err := op.Poll(ctx)
	if err != nil || got.GetLatestCreatedExecution().GetName() != job.Name+"/executions/nightly-first" {
		t.Fatalf("job after start: %v, %v", got, err)
	}
	execution := got.LatestCreatedExecution.Name
	if e.execution(execution).GetCompletionTime() != nil {
		t.Fatal("the start token waited for completion")
	}
	got.Labels = map[string]string{"team": "batch"}
	op, err = e.jobs.UpdateJob(ctx, &runpb.UpdateJobRequest{Job: got})
	if err != nil {
		t.Fatal(err)
	}
	e.wait(op.Name())
	updated, err := op.Poll(ctx)
	if err != nil || updated.GetExecutionCount() != 1 {
		t.Fatalf("repeating the token ran the job again: %v, %v", updated, err)
	}
	close(g.release)
}
