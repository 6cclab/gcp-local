package spanner

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/spanner"
	pb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var resourceID = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

func (s *Service) resourceDB(name string) (*sql.DB, error) {
	project := projectOf(name)
	if project == "" {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid resource name %q.", name)
	}
	return s.projectDB(project)
}

type backupData struct {
	DDL  []string
	Rows []byte
}

func validExpiry(now time.Time, expiry *timestamppb.Timestamp) error {
	if expiry == nil || expiry.CheckValid() != nil || gcplocal.Expired(now, expiry) {
		return status.Error(codes.InvalidArgument, "expire_time must be in the future.")
	}
	return nil
}

func (s *Service) progress() *pb.OperationProgress {
	now := timestamppb.New(s.opts.Now())
	return &pb.OperationProgress{StartTime: now, EndTime: now, ProgressPercent: 100}
}

func (a *databaseAdmin) CreateBackup(ctx context.Context, r *pb.CreateBackupRequest) (*longrunningpb.Operation, error) {
	if err := a.s.createBackup(ctx, r); err != nil {
		return nil, err
	}
	name := r.Parent + "/backups/" + r.BackupId
	backup, err := a.GetBackup(ctx, &pb.GetBackupRequest{Name: name})
	if err != nil {
		return nil, err
	}
	return a.s.ops.Complete(r.Parent, backup, &pb.CreateBackupMetadata{Name: name, Database: backup.Database, Progress: a.s.progress()})
}

func (s *Service) createBackup(ctx context.Context, r *pb.CreateBackupRequest) error {
	backup := r.GetBackup()
	parent, _, ok := splitName(backup.GetDatabase())
	if !ok || parent != r.GetParent() || !resourceID.MatchString(r.GetBackupId()) {
		return status.Error(codes.InvalidArgument, "A backup ID and a database in the parent instance are required.")
	}
	if err := validExpiry(s.opts.Now(), backup.GetExpireTime()); err != nil {
		return err
	}
	db, err := s.resourceDB(parent)
	if err != nil {
		return err
	}
	bound := spanner.StrongRead()
	if version := backup.GetVersionTime(); version != nil {
		if err := version.CheckValid(); err != nil {
			return status.Error(codes.InvalidArgument, "version_time must be a valid timestamp.")
		}
		bound = spanner.ReadTimestamp(version.AsTime())
	}
	created := timestamppb.New(s.opts.Now())
	database, err := s.databases.GetDatabase(ctx, &pb.GetDatabaseRequest{Name: backup.Database})
	if err != nil {
		return err
	}
	ddl, err := s.databases.GetDatabaseDdl(ctx, &pb.GetDatabaseDdlRequest{Database: backup.Database})
	if err != nil {
		return err
	}
	var rows bytes.Buffer
	w := newRowsWriter(&rows)
	if err := s.exportRows(ctx, backup.Database, ddl.Statements, database.DatabaseDialect == pb.DatabaseDialect_POSTGRESQL, bound, w); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	data, err := json.Marshal(backupData{DDL: ddl.Statements, Rows: rows.Bytes()})
	if err != nil {
		return err
	}
	backup = proto.Clone(backup).(*pb.Backup)
	backup.Name = parent + "/backups/" + r.BackupId
	backup.CreateTime = created
	if backup.VersionTime == nil {
		backup.VersionTime = backup.CreateTime
	}
	backup.State = pb.Backup_READY
	backup.DatabaseDialect = database.DatabaseDialect
	backup.SizeBytes = int64(rows.Len())
	backup.MaxExpireTime = timestamppb.New(backup.CreateTime.AsTime().Add(366 * 24 * time.Hour))
	return gcplocal.Record(db, backup.Name, backup, data, backup.ExpireTime, false)
}

func (s *Service) readBackup(name string, data *[]byte) (*pb.Backup, error) {
	db, err := s.resourceDB(name)
	if err != nil {
		return nil, err
	}
	if _, _, ok := splitName(name); !ok || len(strings.Split(name, "/")) != 6 || !strings.Contains(name, "/backups/") {
		return nil, status.Error(codes.InvalidArgument, "Invalid backup name.")
	}
	backup := &pb.Backup{}
	if err := gcplocal.ReadRecord(db, name, backup, data); err != nil {
		return nil, err
	}
	if gcplocal.Expired(s.opts.Now(), backup.ExpireTime) {
		return nil, status.Errorf(codes.NotFound, "Backup %s not found.", name)
	}
	return backup, nil
}

func (a *databaseAdmin) GetBackup(_ context.Context, r *pb.GetBackupRequest) (*pb.Backup, error) {
	return a.s.readBackup(r.GetName(), nil)
}

func (a *databaseAdmin) ListBackups(_ context.Context, r *pb.ListBackupsRequest) (*pb.ListBackupsResponse, error) {
	db, err := a.s.resourceDB(r.GetParent())
	if err != nil {
		return nil, err
	}
	backups, err := gcplocal.ListRecords(db, r.GetParent()+"/backups/", func() *pb.Backup { return &pb.Backup{} })
	if err != nil {
		return nil, err
	}
	now := a.s.opts.Now()
	active := backups[:0]
	for _, backup := range backups {
		if !gcplocal.Expired(now, backup.ExpireTime) {
			active = append(active, backup)
		}
	}
	items, token, err := gcplocal.Page(r.GetPageSize(), r.GetPageToken(), active)
	return &pb.ListBackupsResponse{Backups: items, NextPageToken: token}, err
}

func (a *databaseAdmin) CopyBackup(ctx context.Context, r *pb.CopyBackupRequest) (*longrunningpb.Operation, error) {
	if !resourceID.MatchString(r.GetBackupId()) {
		return nil, status.Error(codes.InvalidArgument, "Invalid backup ID.")
	}
	if err := validExpiry(a.s.opts.Now(), r.GetExpireTime()); err != nil {
		return nil, err
	}
	if _, err := a.s.instances.GetInstance(ctx, &instancepb.GetInstanceRequest{Name: r.GetParent()}); err != nil {
		return nil, err
	}
	var data []byte
	backup, err := a.s.readBackup(r.GetSourceBackup(), &data)
	if err != nil {
		return nil, err
	}
	db, err := a.s.resourceDB(r.GetParent())
	if err != nil {
		return nil, err
	}
	backup.Name = r.Parent + "/backups/" + r.BackupId
	backup.ExpireTime = r.ExpireTime
	if err := gcplocal.Record(db, backup.Name, backup, data, backup.ExpireTime, false); err != nil {
		return nil, err
	}
	return a.s.ops.Complete(r.Parent, backup, &pb.CopyBackupMetadata{Name: backup.Name, SourceBackup: r.SourceBackup, Progress: a.s.progress()})
}

func (a *databaseAdmin) UpdateBackup(_ context.Context, r *pb.UpdateBackupRequest) (*pb.Backup, error) {
	name := r.GetBackup().GetName()
	backup, err := a.s.readBackup(name, nil)
	if err != nil {
		return nil, err
	}
	if paths := r.GetUpdateMask().GetPaths(); len(paths) != 1 || paths[0] != "expire_time" {
		return nil, status.Error(codes.InvalidArgument, "Only expire_time can be updated.")
	}
	backup.ExpireTime = r.GetBackup().GetExpireTime()
	if err := validExpiry(a.s.opts.Now(), backup.ExpireTime); err != nil {
		return nil, err
	}
	db, err := a.s.resourceDB(name)
	if err != nil {
		return nil, err
	}
	return backup, gcplocal.Record(db, name, backup, nil, backup.ExpireTime, true)
}

func (a *databaseAdmin) DeleteBackup(_ context.Context, r *pb.DeleteBackupRequest) (*emptypb.Empty, error) {
	a.s.maintenanceMu.Lock()
	defer a.s.maintenanceMu.Unlock()
	name := r.GetName()
	if _, err := a.s.readBackup(name, nil); err != nil {
		return nil, err
	}
	db, err := a.s.resourceDB(name)
	if err != nil {
		return nil, err
	}
	if err := gcplocal.DeleteRecord(db, name); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

func (a *databaseAdmin) RestoreDatabase(ctx context.Context, r *pb.RestoreDatabaseRequest) (*longrunningpb.Operation, error) {
	s := a.s
	if !resourceID.MatchString(r.GetDatabaseId()) {
		return nil, status.Error(codes.InvalidArgument, "Invalid database ID.")
	}
	var raw []byte
	backup, err := s.readBackup(r.GetBackup(), &raw)
	if err != nil {
		return nil, err
	}
	var data backupData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	name := r.Parent + "/databases/" + r.DatabaseId
	postgres := backup.DatabaseDialect == pb.DatabaseDialect_POSTGRESQL
	quote := "`"
	if postgres {
		quote = `"`
	}
	op, err := s.databases.CreateDatabase(ctx, &pb.CreateDatabaseRequest{
		Parent: r.Parent, CreateStatement: "CREATE DATABASE " + quote + r.DatabaseId + quote,
		DatabaseDialect: backup.DatabaseDialect,
	})
	if err = operationError(op, err); err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			s.databases.DropDatabase(cleanup, &pb.DropDatabaseRequest{Database: name})
		}
	}()
	if len(data.DDL) != 0 {
		op, err := s.databases.UpdateDatabaseDdl(ctx, &pb.UpdateDatabaseDdlRequest{Database: name, Statements: data.DDL})
		if err := operationError(op, err); err != nil {
			return nil, err
		}
	}
	if err := s.restoreRows(ctx, name, data.DDL, postgres, bytes.NewReader(data.Rows)); err != nil {
		return nil, err
	}
	database, err := s.databases.GetDatabase(ctx, &pb.GetDatabaseRequest{Name: name})
	if err != nil {
		return nil, err
	}
	if err := s.record(ctx, projectOf(name)); err != nil {
		return nil, err
	}
	s.writeTo(name)
	success = true
	info := &pb.BackupInfo{Backup: backup.Name, CreateTime: backup.CreateTime, VersionTime: backup.VersionTime, SourceDatabase: backup.Database}
	database.RestoreInfo = &pb.RestoreInfo{SourceType: pb.RestoreSourceType_BACKUP, SourceInfo: &pb.RestoreInfo_BackupInfo{BackupInfo: info}}
	return s.ops.Complete(r.Parent, database, &pb.RestoreDatabaseMetadata{
		Name: name, SourceType: pb.RestoreSourceType_BACKUP, SourceInfo: &pb.RestoreDatabaseMetadata_BackupInfo{BackupInfo: info}, Progress: s.progress(),
	})
}

func operationError(op *longrunningpb.Operation, err error) error {
	if err == nil && op.GetError() != nil {
		return status.FromProto(op.GetError()).Err()
	}
	return err
}
