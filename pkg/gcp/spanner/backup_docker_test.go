package spanner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	pb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

func TestDockerBackupRestoreAndDatabaseIAM(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var clock atomic.Int64
	clock.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }

	dir := t.TempDir()
	svc, err := Open(dir, Options{Runtime: &containers.Docker{}, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	handler, err := svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	guard := iamcheck.New(iamcheck.Options{StateDir: dir, Now: now})
	defer guard.Close()
	server := httptest.NewUnstartedServer(guard.Wrap(handler))
	server.Config.Protocols = new(http.Protocols)
	server.Config.Protocols.SetUnencryptedHTTP2(true)
	server.Start()
	defer server.Close()
	conn, err := grpc.NewClient(server.Listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	admin := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+iamcheck.AdminToken)
	const project = "projects/my-project"
	const instance = project + "/instances/orders"
	const database = instance + "/databases/shop"
	const restored = instance + "/databases/restored"
	instances := instancepb.NewInstanceAdminClient(conn)
	databases := pb.NewDatabaseAdminClient(conn)
	_, err = instances.CreateInstance(admin, &instancepb.CreateInstanceRequest{
		Parent: project, InstanceId: "orders", Instance: &instancepb.Instance{
			DisplayName: "Orders", Config: project + "/instanceConfigs/regional-us-central1", NodeCount: 1, Labels: map[string]string{"team": "shop"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instances.UpdateInstance(admin, &instancepb.UpdateInstanceRequest{
		Instance:  &instancepb.Instance{Name: instance, Config: project + "/instanceConfigs/nam3"},
		FieldMask: &fieldmaskpb.FieldMask{Paths: []string{"config"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err := instances.ListInstances(admin, &instancepb.ListInstancesRequest{Parent: project, Filter: "name:orders labels.team:shop state:READY"})
	if err != nil || len(list.GetInstances()) != 1 || list.Instances[0].Config != project+"/instanceConfigs/nam3" {
		t.Fatalf("list after moving instance: %v, %v", list, err)
	}
	_, err = databases.CreateDatabase(admin, &pb.CreateDatabaseRequest{
		Parent: instance, CreateStatement: "CREATE DATABASE `shop`",
		ExtraStatements: []string{"CREATE TABLE orders (id INT64 NOT NULL, status STRING(20)) PRIMARY KEY (id)"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rpc := spannerpb.NewSpannerClient(conn)
	writeSession, err := rpc.CreateSession(admin, &spannerpb.CreateSessionRequest{Database: database})
	if err != nil {
		t.Fatal(err)
	}
	_, err = rpc.Commit(admin, &spannerpb.CommitRequest{
		Session: writeSession.Name,
		Transaction: &spannerpb.CommitRequest_SingleUseTransaction{SingleUseTransaction: &spannerpb.TransactionOptions{
			Mode: &spannerpb.TransactionOptions_ReadWrite_{ReadWrite: &spannerpb.TransactionOptions_ReadWrite{}},
		}},
		Mutations: []*spannerpb.Mutation{{Operation: &spannerpb.Mutation_Insert{Insert: &spannerpb.Mutation_Write{
			Table: "orders", Columns: []string{"id", "status"},
			Values: []*structpb.ListValue{
				{Values: []*structpb.Value{structpb.NewStringValue("1"), structpb.NewStringValue("paid")}},
				{Values: []*structpb.Value{structpb.NewStringValue("2"), structpb.NewStringValue("paid")}},
			},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	backupReq := &pb.CreateBackupRequest{
		Parent: instance, BackupId: "manual",
		Backup: &pb.Backup{Database: database, ExpireTime: timestamppb.New(now().Add(8 * time.Hour))},
	}
	if _, err := svc.databases.CreateBackup(admin, backupReq); status.Code(err) != codes.Unimplemented {
		t.Fatalf("the Docker emulator's CreateBackup returned %v, want Unimplemented", err)
	}
	backup, err := databases.CreateBackup(admin, backupReq)
	if err != nil || !backup.GetDone() {
		t.Fatalf("create backup: %v, %v", backup, err)
	}
	const backupName = instance + "/backups/manual"
	copied, err := databases.CopyBackup(admin, &pb.CopyBackupRequest{
		Parent: instance, BackupId: "copy", SourceBackup: backupName, ExpireTime: timestamppb.New(now().Add(8 * time.Hour)),
	})
	if err != nil || !copied.GetDone() {
		t.Fatalf("copy backup: %v, %v", copied, err)
	}
	if _, err := databases.DeleteBackup(admin, &pb.DeleteBackupRequest{Name: backupName}); err != nil {
		t.Fatal(err)
	}
	restore, err := databases.RestoreDatabase(admin, &pb.RestoreDatabaseRequest{
		Parent: instance, DatabaseId: "restored", Source: &pb.RestoreDatabaseRequest_Backup{Backup: instance + "/backups/copy"},
	})
	if err != nil {
		t.Fatal(err)
	}
	op, err := longrunningpb.NewOperationsClient(conn).GetOperation(admin, &longrunningpb.GetOperationRequest{Name: restore.Name})
	if err != nil || !op.GetDone() || op.GetResponse() == nil {
		t.Fatalf("restore operation: %v, %v", op, err)
	}

	t.Run("database binding grants a read", func(t *testing.T) {
		// The admin creates the session so the denied caller reaches the read
		// permission check directly.
		session, err := rpc.CreateSession(admin, &spannerpb.CreateSessionRequest{Database: restored})
		if err != nil {
			t.Fatal(err)
		}
		req := &spannerpb.ExecuteSqlRequest{Session: session.Name, Sql: "SELECT id, status FROM orders ORDER BY id"}
		reader := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer gcp-local:user:reader@example.com")
		if _, err := rpc.ExecuteSql(reader, req); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("read without grant: %v", err)
		}
		_, err = databases.SetIamPolicy(admin, &iampb.SetIamPolicyRequest{Resource: restored, Policy: &iampb.Policy{Bindings: []*iampb.Binding{{
			Role: "roles/spanner.databaseReader", Members: []string{"user:reader@example.com"},
		}}}})
		if err != nil {
			t.Fatal(err)
		}
		result, err := rpc.ExecuteSql(reader, req)
		if err != nil || len(result.GetRows()) != 2 || result.Rows[0].Values[1].GetStringValue() != "paid" || result.Rows[1].Values[0].GetStringValue() != "2" {
			t.Fatalf("restored rows with database grant: %v, %v", result, err)
		}
	})
	_, err = databases.CreateBackupSchedule(admin, &pb.CreateBackupScheduleRequest{
		Parent: database, BackupScheduleId: "daily",
		BackupSchedule: &pb.BackupSchedule{
			Spec:              &pb.BackupScheduleSpec{ScheduleSpec: &pb.BackupScheduleSpec_CronSpec{CronSpec: &pb.CrontabSpec{Text: "0 12 * * *"}}},
			RetentionDuration: durationpb.New(24 * time.Hour),
			BackupTypeSpec:    &pb.BackupSchedule_FullBackupSpec{FullBackupSpec: &pb.FullBackupSpec{}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	clock.Add(int64(12 * time.Hour))
	if err := svc.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	items, err := databases.ListBackups(admin, &pb.ListBackupsRequest{Parent: instance})
	if err != nil || len(items.GetBackups()) != 1 || items.Backups[0].Name != instance+"/backups/scheduled-shop-daily-20260101-120000" {
		t.Fatalf("backups after clock tick: %v, %v", items, err)
	}
}
