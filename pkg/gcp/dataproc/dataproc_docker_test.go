package dataproc

import (
	"context"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	dataproc "cloud.google.com/go/dataproc/v2/apiv1"
	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	opb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	cloudstorage "cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

func TestDockerSpark(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Spark in Docker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	docker := &containers.Docker{}
	if err := docker.Available(ctx); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store := testStorage(t, dir)
	storageServer := httptest.NewUnstartedServer(store.Handler())
	storageServer.Listener.Close()
	storageServer.Listener = result(net.Listen("tcp4", "0.0.0.0:0"))(t)
	storageServer.Start()
	defer storageServer.Close()
	_, port, err := net.SplitHostPort(storageServer.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	runtime := NewDockerRuntime(docker, store, dir, "http://host.docker.internal:"+port)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		labels := map[string]string{containers.LabelState: local.StateKey(dir)}
		if err := docker.StopAll(cleanup, labels); err != nil {
			t.Error(err)
		}
		if err := docker.RemoveNetworks(cleanup, local.StateKey(dir)); err != nil {
			t.Error(err)
		}
	})
	service := Open(dir, Options{Runtime: runtime, Storage: store, MaxWorkers: 2})
	defer service.Close()
	server := testServer(t, service)
	opts := []option.ClientOption{option.WithEndpoint(server.URL), option.WithoutAuthentication()}
	clusters := result(dataproc.NewClusterControllerRESTClient(ctx, opts...))(t)
	defer clusters.Close()
	jobs := result(dataproc.NewJobControllerRESTClient(ctx, opts...))(t)
	defer jobs.Close()
	batches := result(dataproc.NewBatchControllerRESTClient(ctx, opts...))(t)
	defer batches.Close()

	const bucket = "spark-test-input"
	if err := store.EnsureBucket(testProject, bucket, testRegion); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"words.txt": "red blue red\nblue green\n",
		"init.sh":   "#!/bin/bash\necho initialized >/tmp/dataproc-initialized\n",
		"check.sql": "SELECT 6 * 7 AS answer;\n",
		"words.py": `import sys
from pyspark.sql import SparkSession, functions as F
spark = SparkSession.builder.appName("Word count").getOrCreate()
(spark.read.text(sys.argv[1])
    .select(F.explode(F.split("value", " ")).alias("word"))
    .groupBy("word").count().coalesce(1).write.json(sys.argv[2]))
`,
	} {
		if err := store.WriteObject(bucket, name, "text/plain", strings.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}

	clusterReq := singleCluster()
	clusterReq.Cluster.Config.InitializationActions = []*pb.NodeInitializationAction{{ExecutableFile: "gs://" + bucket + "/init.sh"}}
	create := result(clusters.CreateCluster(ctx, clusterReq))(t)
	waitResult(t, ctx, service, create.Name(), new(pb.Cluster))
	submit := result(jobs.SubmitJobAsOperation(ctx, &pb.SubmitJobRequest{ProjectId: testProject, Region: testRegion, Job: &pb.Job{
		Reference: &pb.JobReference{JobId: "word-count"},
		Placement: &pb.JobPlacement{ClusterName: "spark"},
		TypeJob:   &pb.Job_PysparkJob{PysparkJob: &pb.PySparkJob{MainPythonFileUri: "gs://" + bucket + "/words.py", Args: []string{"gs://" + bucket + "/words.txt", "gs://" + bucket + "/output"}}},
	}}))(t)
	job, err := submit.Wait(ctx)
	if err != nil {
		j := result(jobs.GetJob(ctx, &pb.GetJobRequest{ProjectId: testProject, Region: testRegion, JobId: "word-count"}))(t)
		t.Fatalf("%v\n%s", err, readOutput(t, store, j.DriverOutputResourceUri+".000000000"))
	}
	if !job.Done {
		t.Fatal(job)
	}

	client := result(cloudstorage.NewClient(ctx, option.WithEndpoint(storageServer.URL+"/storage/v1/"), option.WithoutAuthentication()))(t)
	defer client.Close()
	objects := client.Bucket(bucket).Objects(ctx, &cloudstorage.Query{Prefix: "output/part-"})
	var counts string
	for {
		object, err := objects.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		counts += readOutput(t, store, "gs://"+bucket+"/"+object.Name)
	}
	for _, want := range []string{`"word":"red","count":2`, `"word":"blue","count":2`, `"word":"green","count":1`} {
		if !strings.Contains(counts, want) {
			t.Fatalf("output %q missing %q", counts, want)
		}
	}

	batchOp := result(batches.CreateBatch(ctx, &pb.CreateBatchRequest{Parent: testParent, BatchId: "sql", Batch: &pb.Batch{
		BatchConfig: &pb.Batch_SparkSqlBatch{SparkSqlBatch: &pb.SparkSqlBatch{QueryFileUri: "gs://" + bucket + "/check.sql"}},
	}}))(t)
	batch, err := batchOp.Wait(ctx)
	if err != nil {
		b := result(batches.GetBatch(ctx, &pb.GetBatchRequest{Name: testParent + "/batches/sql"}))(t)
		t.Fatalf("%v\n%s", err, readOutput(t, store, b.RuntimeInfo.OutputUri))
	}
	if output := readOutput(t, store, batch.RuntimeInfo.OutputUri); batch.State != pb.Batch_SUCCEEDED || !strings.Contains(output, "\n42\n") {
		t.Fatalf("batch %v\n%s", batch, output)
	}
	t.Run("DependentPySparkWorkflow", func(t *testing.T) {
		conn := result(grpc.NewClient(server.Listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials())))(t)
		defer conn.Close()
		templates := pb.NewWorkflowTemplateServiceClient(conn)
		uri := "gs://" + bucket
		sparkStep := func(name, input, output string, prerequisites ...string) *pb.OrderedJob {
			return &pb.OrderedJob{StepId: name, PrerequisiteStepIds: prerequisites,
				JobType: &pb.OrderedJob_PysparkJob{PysparkJob: &pb.PySparkJob{
					MainPythonFileUri: uri + "/words.py", Args: []string{uri + "/" + input, uri + "/" + output},
				}},
			}
		}
		template := result(templates.CreateWorkflowTemplate(ctx, &pb.CreateWorkflowTemplateRequest{Parent: testParent, Template: &pb.WorkflowTemplate{
			Id: "dependent", Placement: &pb.WorkflowTemplatePlacement{Placement: &pb.WorkflowTemplatePlacement_ManagedCluster{
				ManagedCluster: &pb.ManagedCluster{ClusterName: "workflow-managed", Config: singleCluster().Cluster.Config},
			}},
			Jobs: []*pb.OrderedJob{sparkStep("second", "workflow-first", "workflow-second", "first"), sparkStep("first", "words.txt", "workflow-first")},
		}}))(t)
		op := result(templates.InstantiateWorkflowTemplate(ctx, &pb.InstantiateWorkflowTemplateRequest{Name: template.Name}))(t)
		done := result(service.waitWorkflowOperation(ctx, &opb.Operation{Name: op.GetName()}))(t)
		var metadata pb.WorkflowMetadata
		if err := done.Metadata.UnmarshalTo(&metadata); err != nil {
			t.Fatal(err)
		}
		if metadata.State != pb.WorkflowMetadata_DONE || !metadata.GetDeleteCluster().GetDone() ||
			metadata.Graph.Nodes[0].State != pb.WorkflowNode_COMPLETED || metadata.Graph.Nodes[1].State != pb.WorkflowNode_COMPLETED {
			t.Fatalf("workflow metadata: %v", &metadata)
		}
		if _, err := clusters.GetCluster(ctx, &pb.GetClusterRequest{ProjectId: testProject, Region: testRegion, ClusterName: "workflow-managed"}); status.Code(err) != codes.NotFound {
			if err == nil || !strings.Contains(err.Error(), "404") {
				t.Fatalf("managed cluster was not deleted: %v", err)
			}
		}
		objects := client.Bucket(bucket).Objects(ctx, &cloudstorage.Query{Prefix: "workflow-second/part-"})
		if _, err := objects.Next(); err != nil {
			t.Fatal(err)
		}
	})

	deleted := result(clusters.DeleteCluster(ctx, &pb.DeleteClusterRequest{ProjectId: testProject, Region: testRegion, ClusterName: "spark"}))(t)
	if err := deleted.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}
