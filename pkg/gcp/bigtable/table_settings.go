package bigtable

import (
	"context"

	pb "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

func (s *Service) tableSettings(name string) (*pb.Table, error) {
	db, _, err := s.resourceDB(name)
	if err != nil {
		return nil, err
	}
	settings := &pb.Table{}
	err = gcplocal.ReadRecord(db, name+"/settings/default", settings, nil)
	if status.Code(err) == codes.NotFound {
		return settings, nil
	}
	return settings, err
}

func settingsOf(table *pb.Table) *pb.Table {
	return &pb.Table{
		Name: table.GetName(), ChangeStreamConfig: table.GetChangeStreamConfig(),
		AutomatedBackupConfig: table.GetAutomatedBackupConfig(), RowKeySchema: table.GetRowKeySchema(),
	}
}

func copySettings(table, settings *pb.Table) {
	table.ChangeStreamConfig = settings.ChangeStreamConfig
	table.AutomatedBackupConfig = settings.AutomatedBackupConfig
	table.RowKeySchema = settings.RowKeySchema
	table.EffectiveAutomatedBackupPolicy = settings.GetAutomatedBackupPolicy()
}

func validateSettings(settings *pb.Table) error {
	if period := settings.GetChangeStreamConfig().GetRetentionPeriod(); period != nil && (period.CheckValid() != nil || period.AsDuration() <= 0) {
		return status.Error(codes.InvalidArgument, "Change stream retention must be positive.")
	}
	if policy := settings.GetAutomatedBackupPolicy(); policy != nil && !policy.GetDisabled() {
		if period := policy.GetRetentionPeriod(); period != nil && (period.CheckValid() != nil || period.AsDuration() <= 0) {
			return status.Error(codes.InvalidArgument, "Backup retention must be positive.")
		}
		if frequency := policy.GetFrequency(); frequency != nil && (frequency.CheckValid() != nil || frequency.AsDuration() <= 0) {
			return status.Error(codes.InvalidArgument, "Backup frequency must be positive.")
		}
	}
	return nil
}

func (s *Service) saveTableSettings(settings *pb.Table, resetSchedule bool) error {
	db, _, err := s.resourceDB(settings.Name)
	if err != nil {
		return err
	}
	raw, err := proto.Marshal(settings)
	if err != nil {
		return err
	}
	var next any
	if policy := settings.GetAutomatedBackupPolicy(); policy != nil && !policy.GetDisabled() {
		next = s.opts.Now().Add(backupFrequency(policy)).UnixNano()
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO proxy_resources(name,spec,next_run) VALUES(?,?,?)
		ON CONFLICT(name) DO UPDATE SET spec=excluded.spec,
		next_run=CASE WHEN ? THEN excluded.next_run ELSE proxy_resources.next_run END`,
		settings.Name+"/settings/default", raw, next, resetSchedule); err != nil {
		return err
	}
	retention := settings.GetChangeStreamConfig().GetRetentionPeriod().AsDuration()
	if retention == 0 {
		_, err = tx.Exec(`DELETE FROM bt_changes WHERE table_name=?`, settings.Name)
	} else {
		_, err = tx.Exec(`UPDATE bt_changes SET expire_time=commit_time+? WHERE table_name=? AND expire_time>?`,
			retention.Nanoseconds(), settings.Name, s.opts.Now().UnixNano())
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (a *tableAdminServer) CreateTable(ctx context.Context, r *pb.CreateTableRequest) (*pb.Table, error) {
	s := a.s
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	if _, _, err := s.resourceDB(r.GetParent()); err != nil {
		return nil, err
	}
	if r.GetTable() == nil {
		return nil, status.Error(codes.InvalidArgument, "A table definition is required.")
	}
	req := proto.Clone(r).(*pb.CreateTableRequest)
	settings := settingsOf(req.Table)
	settings.Name = req.Parent + "/tables/" + req.TableId
	if err := validateSettings(settings); err != nil {
		return nil, err
	}
	copySettings(req.Table, &pb.Table{})
	if _, err := s.wait(ctx); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	table, err := s.tables.CreateTable(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := s.saveTableSettings(settings, true); err != nil {
		s.tables.DeleteTable(context.WithoutCancel(ctx), &pb.DeleteTableRequest{Name: settings.Name})
		return nil, err
	}
	s.syncTable(settings.Name)
	copySettings(table, settings)
	return table, nil
}

func (a *tableAdminServer) GetTable(ctx context.Context, r *pb.GetTableRequest) (*pb.Table, error) {
	s := a.s
	if _, err := s.wait(ctx); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	table, err := s.tables.GetTable(ctx, r)
	if err != nil {
		return nil, err
	}
	if r.GetView() == pb.Table_NAME_ONLY {
		return table, nil
	}
	settings, err := s.tableSettings(r.GetName())
	if err != nil {
		return nil, err
	}
	copySettings(table, settings)
	return table, nil
}

func (a *tableAdminServer) ListTables(ctx context.Context, r *pb.ListTablesRequest) (*pb.ListTablesResponse, error) {
	s := a.s
	if _, err := s.wait(ctx); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	resp, err := s.tables.ListTables(ctx, r)
	if err != nil {
		return nil, err
	}
	if r.GetView() != pb.Table_NAME_ONLY {
		for _, table := range resp.Tables {
			settings, err := s.tableSettings(table.Name)
			if err != nil {
				return nil, err
			}
			copySettings(table, settings)
		}
	}
	return resp, nil
}

func (a *tableAdminServer) UpdateTable(ctx context.Context, r *pb.UpdateTableRequest) (*longrunningpb.Operation, error) {
	s := a.s
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	name := r.GetTable().GetName()
	if err := s.ensureTable(ctx, name); err != nil {
		return nil, err
	}
	req := proto.Clone(r).(*pb.UpdateTableRequest)
	settings, err := s.tableSettings(name)
	if err != nil {
		return nil, err
	}
	oldPolicy := proto.Clone(settings.GetAutomatedBackupPolicy())
	var enginePaths []string
	changed := false
	for _, path := range snake(r.GetUpdateMask().GetPaths()) {
		switch path {
		case "automated_backup_config":
			settings.AutomatedBackupConfig = req.Table.AutomatedBackupConfig
		case "change_stream_config", "change_stream_config.retention_period", "row_key_schema",
			"automated_backup_policy", "automated_backup_policy.retention_period", "automated_backup_policy.frequency",
			"automated_backup_policy.locations", "automated_backup_policy.disabled", "automated_backup_policy.keep_hot_duration":
			if err := rest.ApplyMask(settings, req.Table, []string{path}); err != nil {
				return nil, err
			}
		default:
			enginePaths = append(enginePaths, path)
			continue
		}
		changed = true
	}
	if !changed {
		op, err := s.tables.UpdateTable(ctx, r)
		if err == nil && op.GetError() == nil {
			s.syncTable(name)
		}
		return op, err
	}
	if err := validateSettings(settings); err != nil {
		return nil, err
	}
	if len(enginePaths) > 0 {
		req.UpdateMask = &fieldmaskpb.FieldMask{Paths: enginePaths}
		copySettings(req.Table, &pb.Table{})
		op, err := s.tables.UpdateTable(ctx, req)
		if err != nil || op.GetError() != nil {
			return op, err
		}
		s.syncTable(name)
	}
	settings.Name = name
	s.writeMu.Lock()
	err = s.saveTableSettings(settings, !proto.Equal(oldPolicy, settings.GetAutomatedBackupPolicy()))
	s.writeMu.Unlock()
	if err != nil {
		return nil, err
	}
	s.signalChanges()
	table, err := a.GetTable(ctx, &pb.GetTableRequest{Name: name, View: pb.Table_FULL})
	if err != nil {
		return nil, err
	}
	n, _, _ := parseChild(name, "tables")
	now := s.operationTime()
	return s.Store.Complete(n.String(), table, &pb.UpdateTableMetadata{Name: name, StartTime: now, EndTime: now})
}

func (a *tableAdminServer) DeleteTable(ctx context.Context, r *pb.DeleteTableRequest) (*emptypb.Empty, error) {
	s := a.s
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	name := r.GetName()
	db, n, err := s.resourceDB(name)
	if err != nil {
		return nil, err
	}
	if err := s.ensureTable(ctx, name); err != nil {
		return nil, err
	}
	res, err := s.tables.DeleteTable(ctx, r)
	if err != nil {
		return nil, err
	}
	s.syncTable(name)
	s.writeTo(n.String())
	s.signalChanges()
	return res, purgeTableState(db, name)
}
