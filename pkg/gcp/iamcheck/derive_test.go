package iamcheck

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/datastore/apiv1/datastorepb"
	"cloud.google.com/go/firestore/apiv1/firestorepb"
	"cloud.google.com/go/monitoring/metricsscope/apiv1/metricsscopepb"
	runpb "cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/spanner/apiv1/spannerpb"
)

func TestSplitWordsAndPlural(t *testing.T) {
	if got := splitWords("CreateServiceLevelObjective"); !slices.Equal(got, []string{"Create", "Service", "Level", "Objective"}) {
		t.Errorf("splitWords: %v", got)
	}
	for in, want := range map[string]string{
		"service": "services", "policy": "policies", "index": "indexes", "address": "addresses", "key": "keys",
		"timeSeries": "timeSeries", "userCreds": "userCreds", "bucket": "buckets", "batch": "batches",
	} {
		if got := plural(in); got != want {
			t.Errorf("plural(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDerivedPermissions(t *testing.T) {
	for full, want := range map[string]string{
		// The convention: service, collection from the noun, verb.
		"google.cloud.run.v2.Services.GetService":                           "run.services.get",
		"google.cloud.run.v2.Services.CreateService":                        "run.services.create",
		"google.cloud.run.v2.Services.ListServices":                         "run.services.list",
		"google.cloud.run.v2.Services.UpdateService":                        "run.services.update",
		"google.cloud.run.v2.Services.DeleteService":                        "run.services.delete",
		"google.cloud.run.v2.Jobs.RunJob":                                   "run.jobs.run",
		"google.cloud.run.v2.Executions.CancelExecution":                    "run.executions.cancel",
		"google.cloud.scheduler.v1.CloudScheduler.PauseJob":                 "cloudscheduler.jobs.pause",
		"google.cloud.redis.v1.CloudRedis.FailoverInstance":                 "redis.instances.failover",
		"google.devtools.artifactregistry.v1.ArtifactRegistry.ListPackages": "artifactregistry.packages.list",
		// An override where Google's name differs.
		"google.cloud.scheduler.v1.CloudScheduler.ResumeJob":   "cloudscheduler.jobs.enable",
		"google.logging.v2.LoggingServiceV2.WriteLogEntries":   "logging.logEntries.create",
		"google.firestore.admin.v1.FirestoreAdmin.CreateIndex": "datastore.schemas.create",
		"google.container.v1.ClusterManager.CreateNodePool":    "container.clusters.update",
		"google.monitoring.v3.MetricService.CreateTimeSeries":  "monitoring.timeSeries.create",
		// Compute: verbs on the service's own collection.
		"google.cloud.compute.v1.Instances.Insert":             "compute.instances.create",
		"google.cloud.compute.v1.Instances.SetLabels":          "compute.instances.setLabels",
		"google.cloud.compute.v1.Instances.AggregatedList":     "compute.instances.list",
		"google.cloud.compute.v1.RegionBackendServices.Patch":  "compute.regionBackendServices.update",
		"google.cloud.compute.v1.RegionDisks.Insert":           "compute.disks.create",
		"google.cloud.compute.v1.InstanceGroupManagers.Resize": "compute.instanceGroupManagers.update",
		"google.cloud.compute.v1.Disks.Resize":                 "compute.disks.resize",
		"google.cloud.compute.v1.Projects.EnableXpnHost":       "compute.organizations.enableXpnHost",
		"google.cloud.compute.v1.GlobalOperations.Wait":        "compute.globalOperations.get",
		// Data planes, named by hand.
		"google.firestore.v1.Firestore.GetDocument": "datastore.entities.get",
		"google.spanner.v1.Spanner.ExecuteSql":      "spanner.databases.select",
		"google.bigtable.v2.Bigtable.MutateRows":    "bigtable.tables.mutateRows",
	} {
		perms, covered := MethodPermissions(full)
		if !covered || !slices.Contains(perms, want) {
			t.Errorf("%s needs %v (covered %v), want %s", full, perms, covered, want)
		}
	}
	// Needing a caller only: marked, or an operation.
	for _, full := range []string{
		"google.cloud.functions.v2.FunctionService.ListRuntimes", "google.cloud.run.v2.Services.TestIamPermissions",
		"google.bigtable.v2.Bigtable.OpenTable",
	} {
		if perms, covered := MethodPermissions(full); !covered || len(perms) != 0 {
			t.Errorf("%s: %v covered %v, want a caller only", full, perms, covered)
		}
	}
	for _, full := range []string{"google.longrunning.Operations.GetOperation", "google.example.v1.Widgets.GetWidget"} {
		if _, covered := MethodPermissions(full); covered {
			t.Errorf("%s is covered, want it left to the service", full)
		}
	}
}

func TestIAMMethodsFollowTheResource(t *testing.T) {
	mt, ok := lookup("google.cloud.run.v2.Jobs.SetIamPolicy")
	if !ok {
		t.Fatal("no method")
	}
	if got := mt.permissionFor("projects/p/locations/l/jobs/j"); got != "run.jobs.setIamPolicy" {
		t.Errorf("a job: %q", got)
	}
	if got := mt.permissionFor("projects/p/locations/l/services/s"); got != "run.services.setIamPolicy" {
		t.Errorf("a service: %q", got)
	}
	// The shared IAMPolicy methods take the API's permissions from the guard that fronts it.
	mt, _ = hintedIAM("spanner", "google.iam.v1.IAMPolicy.GetIamPolicy")
	if got := mt.permissionFor("projects/p/instances/i/databases/d"); got != "spanner.databases.getIamPolicy" {
		t.Errorf("a database: %q", got)
	}
}

func TestResourceOfARequest(t *testing.T) {
	for name, tc := range map[string]struct {
		in   proto.Message
		want string
	}{
		"a name":       {&runpb.GetServiceRequest{Name: "projects/p/locations/l/services/s"}, "projects/p/locations/l/services/s"},
		"a parent":     {&runpb.ListServicesRequest{Parent: "projects/p/locations/l"}, "projects/p/locations/l"},
		"a session":    {&spannerpb.ExecuteSqlRequest{Session: "projects/p/instances/i/databases/d/sessions/s"}, "projects/p/instances/i/databases/d/sessions/s"},
		"a database":   {&firestorepb.CommitRequest{Database: "projects/p/databases/(default)"}, "projects/p/databases/(default)"},
		"a project id": {&datastorepb.LookupRequest{ProjectId: "p"}, "projects/p"},
		"nothing":      {&emptypb.Empty{}, ""},
	} {
		if got := resourceName(tc.in); got != tc.want {
			t.Errorf("%s: resource %q, want %q", name, got, tc.want)
		}
	}
	if got := computeResource(&computepb.InsertInstanceRequest{Project: "p", Zone: "z"}); got != "projects/p" {
		t.Errorf("compute: %q", got)
	}
}

func TestDynamicPermissions(t *testing.T) {
	commit := dataMethods[FirestoreService+".Commit"]
	del := &firestorepb.CommitRequest{Writes: []*firestorepb.Write{{Operation: &firestorepb.Write_Delete{Delete: "x"}}}}
	if got := commit.Dynamic(del); !slices.Equal(got, []string{"datastore.entities.delete"}) {
		t.Errorf("delete: %v", got)
	}
	both := &firestorepb.CommitRequest{Writes: []*firestorepb.Write{
		{Operation: &firestorepb.Write_Delete{Delete: "x"}},
		{Operation: &firestorepb.Write_Update{Update: &firestorepb.Document{}}, CurrentDocument: &firestorepb.Precondition{ConditionType: &firestorepb.Precondition_Exists{Exists: false}}},
	}}
	if got := commit.Dynamic(both); !slices.Equal(got, []string{"datastore.entities.create", "datastore.entities.delete"}) {
		t.Errorf("create and delete: %v", got)
	}

	dsCommit := dataMethods[DatastoreService+".Commit"]
	upsert := &datastorepb.CommitRequest{Mutations: []*datastorepb.Mutation{{Operation: &datastorepb.Mutation_Upsert{Upsert: &datastorepb.Entity{}}}}}
	if got := dsCommit.Dynamic(upsert); !slices.Equal(got, []string{"datastore.entities.create", "datastore.entities.update"}) {
		t.Errorf("upsert: %v", got)
	}

	begin := dataMethods[SpannerService+".BeginTransaction"]
	ro := &spannerpb.BeginTransactionRequest{Options: &spannerpb.TransactionOptions{Mode: &spannerpb.TransactionOptions_ReadOnly_{ReadOnly: &spannerpb.TransactionOptions_ReadOnly{}}}}
	if got := begin.Dynamic(ro); !slices.Equal(got, []string{"spanner.databases.beginReadOnlyTransaction"}) {
		t.Errorf("read-only: %v", got)
	}
	if got := begin.Dynamic(&spannerpb.BeginTransactionRequest{}); !slices.Equal(got, []string{"spanner.databases.beginOrRollbackReadWriteTransaction"}) {
		t.Errorf("read-write: %v", got)
	}
}

func TestActAsPaths(t *testing.T) {
	in := &runpb.CreateServiceRequest{Service: &runpb.Service{Template: &runpb.RevisionTemplate{ServiceAccount: "app@p.iam.gserviceaccount.com"}}}
	if got := accountsIn("google.cloud.run.v2.Services.CreateService", in); !slices.Equal(got, []string{"app@p.iam.gserviceaccount.com"}) {
		t.Errorf("accounts: %v", got)
	}
	if got := accountsIn("google.cloud.run.v2.Services.CreateService", &runpb.CreateServiceRequest{}); len(got) != 0 {
		t.Errorf("no template: %v", got)
	}
	in2 := &computepb.InsertInstanceRequest{InstanceResource: &computepb.Instance{ServiceAccounts: []*computepb.ServiceAccount{
		{Email: proto.String("a@p.iam.gserviceaccount.com")}, {Email: proto.String("b@p.iam.gserviceaccount.com")}}}}
	if got := accountsIn("google.cloud.compute.v1.Instances.Insert", in2); len(got) != 2 {
		t.Errorf("repeated: %v", got)
	}
}

func TestAccountResource(t *testing.T) {
	g := New(Options{})
	for in, want := range map[string]string{
		"app@shop.iam.gserviceaccount.com":                            "projects/shop/serviceAccounts/app@shop.iam.gserviceaccount.com",
		"projects/-/serviceAccounts/app@shop.iam.gserviceaccount.com": "projects/shop/serviceAccounts/app@shop.iam.gserviceaccount.com",
		"123456-compute@developer.gserviceaccount.com":                "projects/123456/serviceAccounts/123456-compute@developer.gserviceaccount.com",
		"shop@appspot.gserviceaccount.com":                            "projects/shop/serviceAccounts/shop@appspot.gserviceaccount.com",
		"someone@example.com":                                         "projects/-/serviceAccounts/someone@example.com",
	} {
		if got := g.accountResource(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// Metrics scope requests are checked on the scoping project.
func TestMetricsScopeResource(t *testing.T) {
	for _, tc := range []struct {
		in   proto.Message
		want string
	}{
		{&metricsscopepb.GetMetricsScopeRequest{Name: "locations/global/metricsScopes/host"}, "projects/host"},
		{&metricsscopepb.CreateMonitoredProjectRequest{Parent: "locations/global/metricsScopes/host"}, "projects/host"},
		{&metricsscopepb.DeleteMonitoredProjectRequest{Name: "locations/global/metricsScopes/host/projects/other"}, "projects/host"},
		{&metricsscopepb.ListMetricsScopesByMonitoredProjectRequest{MonitoredResourceContainer: "projects/other"}, "projects/other"},
	} {
		if got := resourceName(tc.in); got != tc.want {
			t.Errorf("%T: got %q, want %q", tc.in, got, tc.want)
		}
	}
}
