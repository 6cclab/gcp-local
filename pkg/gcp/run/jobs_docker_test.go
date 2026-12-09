package run

import (
	"context"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/run/apiv2/runpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

func TestDockerJobCloudStorageVolume(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Docker tests")
	}
	ctx := context.Background()
	dir := t.TempDir()
	st, err := storage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const bucket = "my-project-job-input"
	if err := st.EnsureBucket("my-project", bucket, "EU"); err != nil {
		t.Fatal(err)
	}
	if err := st.WriteObject(bucket, "order.txt", "text/plain", strings.NewReader("mounted order")); err != nil {
		t.Fatal(err)
	}
	svc, err := Open(dir, Options{Runtime: &containers.Docker{}, BucketDirectory: st.BucketDirectory})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	job := jobOf("alpine:3.20")
	job.CreateExecution = &runpb.Job_RunExecutionToken{RunExecutionToken: "read"}
	tt := job.Template.Template
	tt.Volumes = []*runpb.Volume{{Name: "input", VolumeType: &runpb.Volume_Gcs{Gcs: &runpb.GCSVolumeSource{Bucket: bucket, ReadOnly: true}}}}
	c := tt.Containers[0]
	c.VolumeMounts = []*runpb.VolumeMount{{Name: "input", MountPath: "/input"}}
	c.Command, c.Args = []string{"sh", "-ec"}, []string{`grep -rlx 'mounted order' /input`}
	op, err := svc.CreateJob(ctx, &runpb.CreateJobRequest{Parent: parent, JobId: "read-bucket", Job: job})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, svc: svc}
	if done := e.wait(op.Name); done.GetError() != nil {
		log, _ := svc.TaskLog(parent + "/jobs/read-bucket/executions/read-bucket-read/tasks/read-bucket-read-task0")
		t.Fatalf("execution failed: %v\n%s", done.GetError(), log)
	}
}
