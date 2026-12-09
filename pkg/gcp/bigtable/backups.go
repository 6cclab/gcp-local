package bigtable

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"cloud.google.com/go/bigtable"
	pb "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

type tableImage struct {
	Schema json.RawMessage
	Rows   []byte
}

func (s *Service) captureTable(ctx context.Context, name string) (*pb.Table, []byte, error) {
	n, id, err := parseChild(name, "tables")
	if err != nil {
		return nil, nil, err
	}
	if err := s.ensureTable(ctx, name); err != nil {
		return nil, nil, err
	}
	table, err := s.tables.GetTable(ctx, &pb.GetTableRequest{Name: name, View: pb.Table_FULL})
	if err != nil {
		return nil, nil, err
	}
	client, _, closeClients, err := s.dataClients(ctx, n)
	if err != nil {
		return nil, nil, err
	}
	defer closeClients()
	var buf bytes.Buffer
	w := newRowsWriter(&buf)
	w.Table(id)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	err = client.Open(id).ReadRows(ctx, bigtable.InfiniteRange(""), func(row bigtable.Row) bool {
		w.Row([]byte(row.Key()), cellsOf(row))
		return w.err == nil
	})
	if err != nil {
		return nil, nil, err
	}
	if err := w.Close(); err != nil {
		return nil, nil, err
	}
	return table, buf.Bytes(), nil
}

func (s *Service) restoreTableImage(ctx context.Context, parent, id string, image tableImage) (*pb.Table, error) {
	n, err := parseInstance(parent)
	if err != nil {
		return nil, err
	}
	table := &pb.Table{}
	if err := protojson.Unmarshal(image.Schema, table); err != nil {
		return nil, err
	}
	if _, err := s.wait(ctx); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	if _, _, err := s.resourceDB(parent); err != nil {
		return nil, err
	}
	created, err := s.tables.CreateTable(ctx, &pb.CreateTableRequest{Parent: parent, TableId: id, Table: &pb.Table{
		ColumnFamilies: table.ColumnFamilies, Granularity: table.Granularity,
	}})
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			s.tables.DeleteTable(cleanup, &pb.DeleteTableRequest{Name: created.Name})
		}
	}()
	client, _, closeClients, err := s.dataClients(ctx, n)
	if err != nil {
		return nil, err
	}
	defer closeClients()
	err = loadTableRows(ctx, client, bytes.NewReader(image.Rows), func(string) (string, bool) { return id, true })
	if err != nil {
		return nil, err
	}
	s.syncTable(created.Name)
	s.writeTo(parent)
	success = true
	return created, nil
}

func (s *Service) clusterDB(name string) (*sql.DB, instanceName, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, _, err := s.clusterLocked(name)
	return db, n, err
}

func validateExpiry(now time.Time, expiry *timestamppb.Timestamp) error {
	if expiry == nil || expiry.CheckValid() != nil || gcplocal.Expired(now, expiry) {
		return status.Error(codes.InvalidArgument, "expire_time must be in the future.")
	}
	return nil
}

func (s *Service) createBackup(ctx context.Context, parent, id string, spec *pb.Backup) (*pb.Backup, error) {
	name, err := makeResourceName(parent, "backups", id)
	if err != nil {
		return nil, err
	}
	if err := validateExpiry(s.opts.Now(), spec.GetExpireTime()); err != nil {
		return nil, err
	}
	db, n, err := s.clusterDB(parent)
	if err != nil {
		return nil, err
	}
	source, _, err := parseChild(spec.GetSourceTable(), "tables")
	if err != nil {
		return nil, err
	}
	if n != source {
		return nil, status.Error(codes.InvalidArgument, "The source table must be in the backup's instance.")
	}
	start := s.operationTime()
	table, rows, err := s.captureTable(ctx, spec.SourceTable)
	if err != nil {
		return nil, err
	}
	schema, err := protojson.Marshal(table)
	if err != nil {
		return nil, err
	}
	image, err := json.Marshal(tableImage{Schema: schema, Rows: rows})
	if err != nil {
		return nil, err
	}
	b := proto.Clone(spec).(*pb.Backup)
	b.Name, b.StartTime, b.EndTime = name, start, s.operationTime()
	b.State, b.SizeBytes = pb.Backup_READY, int64(len(rows))
	if b.BackupType == pb.Backup_BACKUP_TYPE_UNSPECIFIED {
		b.BackupType = pb.Backup_STANDARD
	}
	return b, gcplocal.Record(db, name, b, image, b.ExpireTime, false)
}

func (s *Service) readBackup(name string, image *[]byte) (*pb.Backup, error) {
	parent, err := resourceParent(name, "backups")
	if err != nil {
		return nil, err
	}
	db, _, err := s.clusterDB(parent)
	if err != nil {
		return nil, err
	}
	backup := &pb.Backup{}
	if err := gcplocal.ReadRecord(db, name, backup, image); err != nil {
		return nil, err
	}
	if gcplocal.Expired(s.opts.Now(), backup.ExpireTime) {
		return nil, status.Errorf(codes.NotFound, "Backup %s not found.", name)
	}
	return backup, nil
}

func (a *tableAdminServer) CreateBackup(ctx context.Context, r *pb.CreateBackupRequest) (*longrunningpb.Operation, error) {
	a.s.resourceMu.Lock()
	defer a.s.resourceMu.Unlock()
	b, err := a.s.createBackup(ctx, r.GetParent(), r.GetBackupId(), r.GetBackup())
	if err != nil {
		return nil, err
	}
	parent, _, _ := strings.Cut(r.Parent, "/clusters/")
	return a.s.Store.Complete(parent, b, &pb.CreateBackupMetadata{Name: b.Name, SourceTable: b.SourceTable, StartTime: b.StartTime, EndTime: b.EndTime})
}

func (a *tableAdminServer) GetBackup(_ context.Context, r *pb.GetBackupRequest) (*pb.Backup, error) {
	return a.s.readBackup(r.GetName(), nil)
}

func (a *tableAdminServer) ListBackups(_ context.Context, r *pb.ListBackupsRequest) (*pb.ListBackupsResponse, error) {
	parent, cluster, err := parseChild(r.GetParent(), "clusters")
	if err != nil {
		return nil, err
	}
	var backups []*pb.Backup
	if cluster == "-" {
		db, _, err := a.s.resourceDB(parent.String())
		if err != nil {
			return nil, err
		}
		clusters, err := list(db, "bt_clusters", parent.String()+"/clusters/", func() *pb.Cluster { return &pb.Cluster{} })
		if err != nil {
			return nil, err
		}
		for _, cluster := range clusters {
			items, err := listBackups(db, cluster.Name)
			if err != nil {
				return nil, err
			}
			backups = append(backups, items...)
		}
	} else {
		db, _, err := a.s.clusterDB(r.Parent)
		if err != nil {
			return nil, err
		}
		backups, err = listBackups(db, r.Parent)
		if err != nil {
			return nil, err
		}
	}
	active := backups[:0]
	now := a.s.opts.Now()
	for _, b := range backups {
		if !gcplocal.Expired(now, b.ExpireTime) {
			active = append(active, b)
		}
	}
	items, token, err := gcplocal.Page(r.GetPageSize(), r.GetPageToken(), active)
	return &pb.ListBackupsResponse{Backups: items, NextPageToken: token}, err
}

func listBackups(db *sql.DB, parent string) ([]*pb.Backup, error) {
	return gcplocal.ListRecords(db, parent+"/backups/", func() *pb.Backup { return &pb.Backup{} })
}

func (a *tableAdminServer) CopyBackup(_ context.Context, r *pb.CopyBackupRequest) (*longrunningpb.Operation, error) {
	a.s.resourceMu.Lock()
	defer a.s.resourceMu.Unlock()
	name, err := makeResourceName(r.GetParent(), "backups", r.GetBackupId())
	if err != nil {
		return nil, err
	}
	if err := validateExpiry(a.s.opts.Now(), r.GetExpireTime()); err != nil {
		return nil, err
	}
	var data []byte
	backup, err := a.s.readBackup(r.GetSourceBackup(), &data)
	if err != nil {
		return nil, err
	}
	info := backupInfo(backup)
	db, n, err := a.s.clusterDB(r.GetParent())
	if err != nil {
		return nil, err
	}
	now := a.s.operationTime()
	backup.SourceBackup, backup.Name, backup.ExpireTime = backup.Name, name, r.ExpireTime
	backup.StartTime, backup.EndTime = now, now
	if err := gcplocal.Record(db, name, backup, data, backup.ExpireTime, false); err != nil {
		return nil, err
	}
	return a.s.Store.Complete(n.String(), backup, &pb.CopyBackupMetadata{
		Name: name, SourceBackupInfo: info, Progress: &pb.OperationProgress{StartTime: now, EndTime: now, ProgressPercent: 100},
	})
}

func (a *tableAdminServer) UpdateBackup(_ context.Context, r *pb.UpdateBackupRequest) (*pb.Backup, error) {
	a.s.resourceMu.Lock()
	defer a.s.resourceMu.Unlock()
	name := r.GetBackup().GetName()
	paths := snake(r.GetUpdateMask().GetPaths())
	if len(paths) != 1 || paths[0] != "expire_time" {
		return nil, status.Error(codes.InvalidArgument, "Only expire_time can be updated.")
	}
	expiry := r.GetBackup().GetExpireTime()
	if err := validateExpiry(a.s.opts.Now(), expiry); err != nil {
		return nil, err
	}
	backup, err := a.s.readBackup(name, nil)
	if err != nil {
		return nil, err
	}
	db, _, err := a.s.resourceDB(name)
	if err != nil {
		return nil, err
	}
	backup.ExpireTime = expiry
	return backup, gcplocal.Record(db, name, backup, nil, expiry, true)
}

func (a *tableAdminServer) DeleteBackup(_ context.Context, r *pb.DeleteBackupRequest) (*emptypb.Empty, error) {
	a.s.resourceMu.Lock()
	defer a.s.resourceMu.Unlock()
	name := r.GetName()
	if _, err := a.s.readBackup(name, nil); err != nil {
		return nil, err
	}
	db, _, err := a.s.resourceDB(name)
	if err != nil {
		return nil, err
	}
	if err := gcplocal.DeleteRecord(db, name); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

func backupInfo(backup *pb.Backup) *pb.BackupInfo {
	return &pb.BackupInfo{Backup: backup.Name, SourceTable: backup.SourceTable, StartTime: backup.StartTime, EndTime: backup.EndTime}
}

func (a *tableAdminServer) RestoreTable(ctx context.Context, r *pb.RestoreTableRequest) (*longrunningpb.Operation, error) {
	var raw []byte
	backup, err := a.s.readBackup(r.GetBackup(), &raw)
	if err != nil {
		return nil, err
	}
	var image tableImage
	if err := json.Unmarshal(raw, &image); err != nil {
		return nil, err
	}
	start := a.s.operationTime()
	table, err := a.s.restoreTableImage(ctx, r.GetParent(), r.GetTableId(), image)
	if err != nil {
		return nil, err
	}
	info := backupInfo(backup)
	table.RestoreInfo = &pb.RestoreInfo{SourceType: pb.RestoreSourceType_BACKUP, SourceInfo: &pb.RestoreInfo_BackupInfo{BackupInfo: info}}
	return a.s.Store.Complete(r.Parent, table, &pb.RestoreTableMetadata{
		Name: table.Name, SourceType: pb.RestoreSourceType_BACKUP, SourceInfo: &pb.RestoreTableMetadata_BackupInfo{BackupInfo: info},
		Progress: &pb.OperationProgress{StartTime: start, EndTime: a.s.operationTime(), ProgressPercent: 100},
	})
}
