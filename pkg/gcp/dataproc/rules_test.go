package dataproc

import (
	"slices"
	"testing"
	"time"

	pb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
)

func TestFilter(t *testing.T) {
	for _, tc := range []struct {
		expression string
		want       bool
	}{
		{"status.state = ACTIVE AND clusterName = spark labels.team = *", true},
		{"labels.team = \"data\" AND labels.flag = *", true},
		{"status.state=INACTIVE", false},
		{"labels.missing=*", false},
		{`insertTime <= "2026-01-02T00:00:00Z"`, true},
		{`insertTime > "2026-01-02T00:00:00Z"`, false},
	} {
		f := result(parseFilter(tc.expression, "status.state", "clusterName", "insertTime"))(t)
		if got := f.matches(map[string]string{"team": "data", "flag": ""}, map[string]string{"status.state": "RUNNING", "clusterName": "spark", "insertTime": "2026-01-01T23:30:00Z"}); got != tc.want {
			t.Errorf("%q matched %t, want %t", tc.expression, got, tc.want)
		}
	}
	for _, input := range []string{"clusterName", "clusterName != spark", "bad=x", "labels.=x", "clusterName=spark AND", "clusterName=spark OR clusterName=other", `insertTime > "tomorrow"`} {
		if _, err := parseFilter(input, "clusterName", "insertTime"); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
}

func TestSparkCommand(t *testing.T) {
	w := Workload{Main: "/dataproc/jobs/main.py", Args: []string{"arg with spaces", "--flag"}, PyFiles: []string{"helpers.zip"}, Jars: []string{"x.jar", "y.jar"}, Properties: map[string]string{"spark.executor.memory": "1g"}}
	got := sparkCommand(w, "spark://master:7077", map[string]string{"spark.executor.memory": "512m", "spark.cores.max": "2"})
	want := []string{"/opt/spark/bin/spark-submit", "--master", "spark://master:7077", "--conf", "spark.cores.max=2", "--conf", "spark.executor.memory=1g", "--py-files", "helpers.zip", "--jars", "x.jar,y.jar", "/dataproc/jobs/main.py", "arg with spaces", "--flag"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	got = sparkCommand(Workload{SQL: true, Queries: []string{"SELECT 1", "SELECT 2"}}, "local[2]", nil)
	want = []string{"/opt/spark/bin/spark-sql", "--master", "local[2]", "-e", "SELECT 1;\nSELECT 2"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	got = sparkCommand(Workload{Class: "example.Main", Jars: []string{"app.jar"}}, "local[2]", nil)
	want = []string{"/opt/spark/bin/spark-submit", "--master", "local[2]", "--jars", "app.jar", "--class", "example.Main", "app.jar"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestStateHistory(t *testing.T) {
	tick := time.Unix(123, 0)
	s := &Service{opts: Options{Now: func() time.Time { return tick }}}
	j := new(pb.Job)
	s.jobState(j, pb.JobStatus_PENDING, "")
	tick = tick.Add(time.Second)
	s.jobState(j, pb.JobStatus_SETUP_DONE, "")
	s.jobState(j, pb.JobStatus_RUNNING, "")
	if j.Done {
		t.Fatal(j)
	}
	s.jobState(j, pb.JobStatus_ERROR, "driver failed")
	if !j.Done || j.Status.Details != "driver failed" || len(j.StatusHistory) != 3 || j.StatusHistory[0].StateStartTime.Seconds != 123 || j.Status.StateStartTime.Seconds != 124 {
		t.Fatal(j)
	}
	b := new(pb.Batch)
	s.batchState(b, pb.Batch_PENDING, "")
	s.batchState(b, pb.Batch_RUNNING, "")
	s.batchState(b, pb.Batch_CANCELLING, "")
	s.batchState(b, pb.Batch_CANCELLED, "")
	if !batchDone(b.State) || len(b.StateHistory) != 3 || b.StateHistory[2].State != pb.Batch_CANCELLING {
		t.Fatal(b)
	}
	c := new(pb.Cluster)
	s.clusterState(c, pb.ClusterStatus_CREATING, "")
	s.clusterState(c, pb.ClusterStatus_RUNNING, "")
	s.clusterState(c, pb.ClusterStatus_STOPPING, "")
	s.clusterState(c, pb.ClusterStatus_STOPPED, "")
	if len(c.StatusHistory) != 3 || c.StatusHistory[2].State != pb.ClusterStatus_STOPPING {
		t.Fatal(c)
	}
}
