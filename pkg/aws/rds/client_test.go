package rds_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/rds/types"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/rds"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func client(t *testing.T, opts rds.Options) (*sdk.Client, *awstest.Clock, *rds.Service) {
	t.Helper()
	stack := awstest.New(t)
	clock := awstest.NewClock()
	svc := rds.Open(stack.StateDir, clock.Now, opts)
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Error(err)
		}
	})
	stack.Edge.Handle("rds", svc.Handler())
	return sdk.NewFromConfig(stack.Config()), clock, svc
}

func createInput(name string) *sdk.CreateDBInstanceInput {
	return &sdk.CreateDBInstanceInput{DBInstanceIdentifier: aws.String(name), DBInstanceClass: aws.String("db.t3.micro"),
		Engine: aws.String("postgres"), MasterUsername: aws.String("local_admin"), MasterUserPassword: aws.String("localsecret"), DBName: aws.String("app")}
}

func testClient(t *testing.T) (*sdk.Client, *awstest.Clock, *rds.Service, *containerstest.Runtime) {
	t.Helper()
	rt := &containerstest.Runtime{}
	api, clock, svc := client(t, rds.Options{Runtime: rt, Dial: func(context.Context, string, string, string, string) (*sql.DB, error) { return nil, nil }})
	return api, clock, svc, rt
}

func TestInstanceLifecycle(t *testing.T) {
	api, clock, svc, rt := testClient(t)
	ctx := t.Context()
	in := createInput("Test-DB")
	created, err := api.CreateDBInstance(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(created.DBInstance.DBInstanceIdentifier) != "test-db" || aws.ToString(created.DBInstance.DBInstanceStatus) != "creating" ||
		aws.ToString(created.DBInstance.Endpoint.Address) != "localhost" || aws.ToInt32(created.DBInstance.Endpoint.Port) == 0 {
		t.Fatalf("create: %+v", created.DBInstance)
	}
	_, err = api.CreateDBInstance(ctx, in)
	var duplicate *types.DBInstanceAlreadyExistsFault
	if !errors.As(err, &duplicate) {
		t.Fatalf("duplicate: %v", err)
	}
	describe := func(want string) *types.DBInstance {
		t.Helper()
		got, err := api.DescribeDBInstances(ctx, &sdk.DescribeDBInstancesInput{DBInstanceIdentifier: in.DBInstanceIdentifier})
		if err != nil {
			t.Fatal(err)
		}
		r := &got.DBInstances[0]
		if aws.ToString(r.DBInstanceStatus) != want {
			t.Fatalf("status %s, want %s", aws.ToString(r.DBInstanceStatus), want)
		}
		return r
	}
	clock.Advance(time.Second)
	svc.Tick(ctx)
	describe("backing-up")
	clock.Advance(time.Second)
	describe("available")
	changed, err := api.ModifyDBInstance(ctx, &sdk.ModifyDBInstanceInput{DBInstanceIdentifier: in.DBInstanceIdentifier,
		DBInstanceClass: aws.String("db.t3.small"), AllocatedStorage: aws.Int32(30), ApplyImmediately: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(changed.DBInstance.DBInstanceStatus) != "modifying" || aws.ToInt32(changed.DBInstance.AllocatedStorage) != 30 {
		t.Fatalf("modify: %+v", changed.DBInstance)
	}
	clock.Advance(time.Second)
	_, err = api.StopDBInstance(ctx, &sdk.StopDBInstanceInput{DBInstanceIdentifier: in.DBInstanceIdentifier})
	if err != nil {
		t.Fatal(err)
	}
	describe("stopping")
	clock.Advance(time.Second)
	describe("stopped")
	if len(rt.Started) != 1 {
		t.Fatalf("started: %d", len(rt.Started))
	}
	_, err = api.StartDBInstance(ctx, &sdk.StartDBInstanceInput{DBInstanceIdentifier: in.DBInstanceIdentifier})
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	describe("available")
	_, err = api.DeleteDBInstance(ctx, &sdk.DeleteDBInstanceInput{DBInstanceIdentifier: in.DBInstanceIdentifier})
	// InvalidParameterCombination is a common Query error, represented as a GenericAPIError.
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) || coded.ErrorCode() != "InvalidParameterCombination" {
		t.Fatalf("missing final snapshot: %v", err)
	}
	_, err = api.DeleteDBInstance(ctx, &sdk.DeleteDBInstanceInput{DBInstanceIdentifier: in.DBInstanceIdentifier, SkipFinalSnapshot: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	describe("deleting")
	clock.Advance(time.Second)
	_, err = api.DescribeDBInstances(ctx, &sdk.DescribeDBInstancesInput{DBInstanceIdentifier: in.DBInstanceIdentifier})
	var missing *types.DBInstanceNotFoundFault
	if !errors.As(err, &missing) {
		t.Fatalf("missing: %v", err)
	}
}

func TestDescribeAndSnapshotMetadata(t *testing.T) {
	api, clock, _, _ := testClient(t)
	ctx := t.Context()
	for i := range 21 {
		_, err := api.CreateDBInstance(ctx, createInput(fmt.Sprintf("db-%02d", i)))
		if err != nil {
			t.Fatal(err)
		}
	}
	in := &sdk.DescribeDBInstancesInput{MaxRecords: aws.Int32(20), Filters: []types.Filter{{Name: aws.String("engine"), Values: []string{"postgres"}}}}
	first, err := api.DescribeDBInstances(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.DBInstances) != 20 || first.Marker == nil {
		t.Fatalf("first page: %d instances, marker %v", len(first.DBInstances), first.Marker)
	}
	in.Marker = first.Marker
	second, err := api.DescribeDBInstances(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.DBInstances) != 1 || second.Marker != nil {
		t.Fatalf("second page: %+v", second)
	}
	in.Filters[0].Values = []string{"mysql"}
	in.Marker = nil
	unmatched, err := api.DescribeDBInstances(ctx, in)
	if err != nil || len(unmatched.DBInstances) != 0 {
		t.Fatalf("engine filter: %v %v", unmatched, err)
	}
	clock.Advance(2 * time.Second)
	snap, err := api.CreateDBSnapshot(ctx, &sdk.CreateDBSnapshotInput{DBInstanceIdentifier: aws.String("db-00"), DBSnapshotIdentifier: aws.String("snapshot")})
	if err != nil {
		t.Fatal(err)
	}
	if snap.DBSnapshot.SnapshotCreateTime == nil || aws.ToString(snap.DBSnapshot.Status) != "available" || aws.ToString(snap.DBSnapshot.DBSnapshotArn) != "arn:aws:rds:us-east-1:000000000000:snapshot:snapshot" {
		t.Fatalf("snapshot: %+v", snap.DBSnapshot)
	}
	copied, err := api.CopyDBSnapshot(ctx, &sdk.CopyDBSnapshotInput{SourceDBSnapshotIdentifier: snap.DBSnapshot.DBSnapshotArn, TargetDBSnapshotIdentifier: aws.String("copied")})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(copied.DBSnapshot.SourceDBSnapshotIdentifier) != aws.ToString(snap.DBSnapshot.DBSnapshotArn) {
		t.Fatalf("copy: %+v", copied.DBSnapshot)
	}
	list, err := api.DescribeDBSnapshots(ctx, &sdk.DescribeDBSnapshotsInput{DBInstanceIdentifier: aws.String("db-00"), SnapshotType: aws.String("manual")})
	if err != nil || len(list.DBSnapshots) != 2 {
		t.Fatalf("describe snapshots: %v %v", list, err)
	}
}

func TestAuroraMembersAndFailover(t *testing.T) {
	api, clock, _, runtime := testClient(t)
	ctx := t.Context()
	cluster, err := api.CreateDBCluster(ctx, &sdk.CreateDBClusterInput{
		DBClusterIdentifier: aws.String("cluster"), Engine: aws.String("aurora-postgresql"),
		MasterUsername: aws.String("local_admin"), MasterUserPassword: aws.String("localsecret"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"original", "candidate"} {
		out, err := api.CreateDBInstance(ctx, &sdk.CreateDBInstanceInput{
			DBInstanceIdentifier: aws.String(name), DBClusterIdentifier: cluster.DBCluster.DBClusterIdentifier,
			DBInstanceClass: aws.String("db.t3.medium"), Engine: cluster.DBCluster.Engine,
		})
		if err != nil {
			t.Fatal(err)
		}
		if aws.ToInt32(out.DBInstance.Endpoint.Port) != aws.ToInt32(cluster.DBCluster.Port) {
			t.Fatal("member does not share cluster endpoint")
		}
	}
	if len(runtime.Started) != 1 || runtime.Started[0].Port != "5432" {
		t.Fatalf("cluster containers: %+v", runtime.Started)
	}
	clock.Advance(time.Second)
	before, err := api.DescribeDBClusters(ctx, &sdk.DescribeDBClustersInput{DBClusterIdentifier: cluster.DBCluster.DBClusterArn})
	if err != nil {
		t.Fatal(err)
	}
	writer := func(c *types.DBCluster) string {
		t.Helper()
		var writer string
		for _, member := range c.DBClusterMembers {
			if aws.ToBool(member.IsClusterWriter) {
				if writer != "" {
					t.Fatal("two cluster writers")
				}
				writer = aws.ToString(member.DBInstanceIdentifier)
			}
		}
		return writer
	}
	if got := writer(&before.DBClusters[0]); got != "original" {
		t.Errorf("initial writer %q", got)
	}
	_, err = api.FailoverDBCluster(ctx, &sdk.FailoverDBClusterInput{DBClusterIdentifier: cluster.DBCluster.DBClusterIdentifier, TargetDBInstanceIdentifier: aws.String("absent")})
	if err == nil {
		t.Fatal("promoted an absent cluster member")
	}
	after, err := api.FailoverDBCluster(ctx, &sdk.FailoverDBClusterInput{DBClusterIdentifier: cluster.DBCluster.DBClusterIdentifier, TargetDBInstanceIdentifier: aws.String("candidate")})
	if err != nil {
		t.Fatal(err)
	}
	if got := writer(after.DBCluster); got != "candidate" {
		t.Errorf("writer after failover %q", got)
	}
	if aws.ToString(after.DBCluster.Status) != "failing-over" {
		t.Errorf("failover status %v", aws.ToString(after.DBCluster.Status))
	}
	clock.Advance(time.Second)
	snapshot, err := api.CreateDBClusterSnapshot(ctx, &sdk.CreateDBClusterSnapshotInput{
		DBClusterIdentifier: cluster.DBCluster.DBClusterIdentifier, DBClusterSnapshotIdentifier: aws.String("snapshot"),
	})
	if err != nil {
		t.Fatal(err)
	}
	restore, err := api.RestoreDBClusterFromSnapshot(ctx, &sdk.RestoreDBClusterFromSnapshotInput{
		DBClusterIdentifier: aws.String("restored"), SnapshotIdentifier: snapshot.DBClusterSnapshot.DBClusterSnapshotArn, Engine: cluster.DBCluster.Engine,
	})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToInt32(restore.DBCluster.Port) == aws.ToInt32(cluster.DBCluster.Port) || len(restore.DBCluster.DBClusterMembers) != 0 {
		t.Fatalf("restored cluster shares runtime state: %+v", restore.DBCluster)
	}
}

func TestDeferredInstanceChanges(t *testing.T) {
	api, clock, _, _ := testClient(t)
	ctx := t.Context()
	input := createInput("maintenance")
	// The test clock starts on Friday at noon UTC.
	input.PreferredMaintenanceWindow = aws.String("fri:12:01-fri:12:31")
	_, err := api.CreateDBInstance(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Second)
	out, err := api.ModifyDBInstance(ctx, &sdk.ModifyDBInstanceInput{
		DBInstanceIdentifier: input.DBInstanceIdentifier, DBInstanceClass: aws.String("db.t3.small"), AllocatedStorage: aws.Int32(40),
	})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(out.DBInstance.DBInstanceClass) != "db.t3.micro" || out.DBInstance.PendingModifiedValues == nil ||
		aws.ToString(out.DBInstance.PendingModifiedValues.DBInstanceClass) != "db.t3.small" {
		t.Fatalf("pending change: %+v", out.DBInstance)
	}
	clock.Advance(58 * time.Second)
	got, err := api.DescribeDBInstances(ctx, &sdk.DescribeDBInstancesInput{DBInstanceIdentifier: input.DBInstanceIdentifier})
	if err != nil {
		t.Fatal(err)
	}
	db := got.DBInstances[0]
	if aws.ToString(db.DBInstanceStatus) != "modifying" || aws.ToInt32(db.AllocatedStorage) != 40 || db.PendingModifiedValues != nil {
		t.Fatalf("maintenance: %+v", db)
	}
}
