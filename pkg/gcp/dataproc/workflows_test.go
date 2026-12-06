package dataproc

import (
	"context"
	"slices"
	"testing"
	"time"

	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	opb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestWorkflowOrder(t *testing.T) {
	jobs := []*pb.OrderedJob{
		{StepId: "last", PrerequisiteStepIds: []string{"middle", "first"}},
		{StepId: "middle", PrerequisiteStepIds: []string{"first"}},
		{StepId: "first"},
	}
	got, err := workflowOrder(jobs)
	if err != nil || !slices.Equal(got, []int{2, 1, 0}) {
		t.Fatalf("workflow order = %v, %v", got, err)
	}
	jobs[2].PrerequisiteStepIds = []string{"last"}
	if _, err := workflowOrder(jobs); err == nil {
		t.Fatal("accepted dependency cycle")
	}
	jobs[2].PrerequisiteStepIds = []string{"missing"}
	if _, err := workflowOrder(jobs); err == nil {
		t.Fatal("accepted unknown prerequisite")
	}
	jobs[2].StepId = "last"
	if _, err := workflowOrder(jobs); err == nil {
		t.Fatal("accepted duplicate step")
	}
}

func TestHiveWorkload(t *testing.T) {
	hive := &pb.HiveJob{Queries: &pb.HiveJob_QueryList{QueryList: &pb.QueryList{Queries: []string{"SELECT 42"}}}}
	ordered := &pb.OrderedJob{JobType: &pb.OrderedJob_HiveJob{HiveJob: hive}}
	work, err := jobWorkload(workflowJob(ordered))
	if err != nil || !work.SQL || !slices.Equal(work.Queries, []string{"SELECT 42"}) {
		t.Fatalf("Hive workload = %+v, %v", work, err)
	}
}

func TestInlineWorkflowSelectsCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir := t.TempDir()
	runtime := &fakeSpark{started: make(chan struct{}, 1), ready: make(chan struct{}), executions: make(chan *fakeExecution, 1)}
	close(runtime.ready)
	s := Open(dir, Options{Runtime: runtime, Storage: testStorage(t, dir)})
	defer s.Close()
	clusterReq := singleCluster()
	clusterReq.Cluster.Labels = map[string]string{"team": "analytics"}
	created := result(s.CreateCluster(ctx, clusterReq))(t)
	result(s.waitWorkflowOperation(ctx, created))(t)

	server := testServer(t, s)
	conn := result(grpc.NewClient(server.Listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials())))(t)
	defer conn.Close()
	client := pb.NewWorkflowTemplateServiceClient(conn)
	req := &pb.InstantiateInlineWorkflowTemplateRequest{Parent: testParent, RequestId: "run-inline",
		Template: &pb.WorkflowTemplate{
			Placement: &pb.WorkflowTemplatePlacement{Placement: &pb.WorkflowTemplatePlacement_ClusterSelector{
				ClusterSelector: &pb.ClusterSelector{ClusterLabels: map[string]string{"team": "analytics"}},
			}},
			Jobs: []*pb.OrderedJob{{StepId: "query", JobType: &pb.OrderedJob_HiveJob{HiveJob: &pb.HiveJob{
				Queries: &pb.HiveJob_QueryList{QueryList: &pb.QueryList{Queries: []string{"SELECT 42"}}},
			}}}},
		},
	}
	op := result(client.InstantiateInlineWorkflowTemplate(ctx, req))(t)
	execution := receive(t, ctx, runtime.executions)
	receive(t, ctx, execution.running)
	if retry := result(client.InstantiateInlineWorkflowTemplate(ctx, req))(t); retry.GetName() != op.GetName() {
		t.Fatalf("retry returned %q, want %q", retry.GetName(), op.GetName())
	}
	progress := result(s.GetOperation(ctx, &opb.GetOperationRequest{Name: op.GetName()}))(t)
	var meta pb.WorkflowMetadata
	if err := progress.GetMetadata().UnmarshalTo(&meta); err != nil {
		t.Fatal(err)
	}
	if meta.GetClusterName() != "spark" || meta.GetGraph().GetNodes()[0].GetState() != pb.WorkflowNode_RUNNING {
		t.Fatalf("inline progress = %v", &meta)
	}
	close(execution.release)
	result(s.waitWorkflowOperation(ctx, op))(t)
	cluster := result(s.GetCluster(ctx, &pb.GetClusterRequest{ProjectId: testProject, Region: testRegion, ClusterName: "spark"}))(t)
	if cluster.GetStatus().GetState() != pb.ClusterStatus_RUNNING {
		t.Fatalf("selected cluster status = %v", cluster.GetStatus())
	}
}
