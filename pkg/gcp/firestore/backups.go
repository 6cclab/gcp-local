package firestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/genproto/googleapis/type/dayofweek"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/emulatorexport"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var backupIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

func checkRetention(schedule *adminpb.BackupSchedule) error {
	retention := schedule.GetRetention()
	if retention == nil || retention.CheckValid() != nil || retention.AsDuration() <= 0 || retention.AsDuration() > 14*7*24*time.Hour {
		return status.Error(codes.InvalidArgument, "Backup retention must be greater than zero and at most 14 weeks.")
	}
	return nil
}

func (a *adminServer) CreateBackupSchedule(_ context.Context, r *adminpb.CreateBackupScheduleRequest) (*adminpb.BackupSchedule, error) {
	in := r.GetBackupSchedule()
	if err := checkRetention(in); err != nil {
		return nil, err
	}
	if in.GetDailyRecurrence() == nil {
		day := in.GetWeeklyRecurrence().GetDay()
		if day < dayofweek.DayOfWeek_MONDAY || day > dayofweek.DayOfWeek_SUNDAY {
			return nil, status.Error(codes.InvalidArgument, "Choose a daily recurrence or a day of the week.")
		}
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, _, err := a.loadDatabase(r.GetParent())
	if err != nil {
		return nil, err
	}
	schedules, err := listSchedules(db, r.GetParent())
	if err != nil {
		return nil, err
	}
	for _, schedule := range schedules {
		if (schedule.GetDailyRecurrence() != nil) == (in.GetDailyRecurrence() != nil) {
			return nil, status.Error(codes.AlreadyExists, "A backup schedule with this recurrence already exists.")
		}
	}
	schedule := proto.Clone(in).(*adminpb.BackupSchedule)
	schedule.Name = r.GetParent() + "/backupSchedules/" + randomUUID()
	schedule.CreateTime = timestamppb.New(a.s.opts.Now())
	schedule.UpdateTime = schedule.CreateTime
	return schedule, save(db, "fs_schedules", schedule.Name, schedule)
}

func listSchedules(db *sql.DB, database string) ([]*adminpb.BackupSchedule, error) {
	return list(db, "fs_schedules", database+"/backupSchedules/", func() *adminpb.BackupSchedule {
		return &adminpb.BackupSchedule{}
	})
}

func (a *adminServer) ListBackupSchedules(_ context.Context, r *adminpb.ListBackupSchedulesRequest) (*adminpb.ListBackupSchedulesResponse, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, _, err := a.loadDatabase(r.GetParent())
	if err != nil {
		return nil, err
	}
	schedules, err := listSchedules(db, r.GetParent())
	return &adminpb.ListBackupSchedulesResponse{BackupSchedules: schedules}, err
}

func (a *adminServer) loadSchedule(name string) (*sql.DB, *adminpb.BackupSchedule, error) {
	database, id, ok := strings.Cut(name, "/backupSchedules/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return nil, nil, status.Errorf(codes.InvalidArgument, "Invalid backup schedule name %q.", name)
	}
	db, _, err := a.loadDatabase(database)
	if err != nil {
		return nil, nil, err
	}
	schedule := &adminpb.BackupSchedule{}
	found, err := load(db, "fs_schedules", name, schedule)
	if err == nil && !found {
		err = status.Errorf(codes.NotFound, "Backup schedule %s does not exist.", name)
	}
	return db, schedule, err
}

func (a *adminServer) GetBackupSchedule(_ context.Context, r *adminpb.GetBackupScheduleRequest) (*adminpb.BackupSchedule, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	_, schedule, err := a.loadSchedule(r.GetName())
	return schedule, err
}

func (a *adminServer) UpdateBackupSchedule(_ context.Context, r *adminpb.UpdateBackupScheduleRequest) (*adminpb.BackupSchedule, error) {
	in := r.GetBackupSchedule()
	for _, p := range r.GetUpdateMask().GetPaths() {
		if p != "retention" {
			return nil, status.Errorf(codes.InvalidArgument, "Backup schedule field %q can't be updated.", p)
		}
	}
	if err := checkRetention(in); err != nil {
		return nil, err
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, schedule, err := a.loadSchedule(in.GetName())
	if err != nil {
		return nil, err
	}
	schedule.Retention = in.GetRetention()
	schedule.UpdateTime = timestamppb.New(a.s.opts.Now())
	return schedule, save(db, "fs_schedules", schedule.Name, schedule)
}

func (a *adminServer) DeleteBackupSchedule(_ context.Context, r *adminpb.DeleteBackupScheduleRequest) (*emptypb.Empty, error) {
	a.s.tickMu.Lock()
	defer a.s.tickMu.Unlock()
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, schedule, err := a.loadSchedule(r.GetName())
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`DELETE FROM fs_backup_runs WHERE name = ?`, schedule.Name); err != nil {
		return nil, err
	}
	_, err = db.Exec(`DELETE FROM fs_schedules WHERE name = ?`, schedule.Name)
	return &emptypb.Empty{}, err
}

func parseLocation(name string) (string, error) {
	p := strings.Split(name, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || p[3] != "-" && !locationIDPattern.MatchString(p[3]) || gcplocal.ValidateProjectID(p[1]) != nil {
		return "", status.Errorf(codes.InvalidArgument, "Invalid location name %q.", name)
	}
	return p[1], nil
}

func (a *adminServer) loadBackup(name string) (*sql.DB, *adminpb.Backup, error) {
	parent, id, ok := strings.Cut(name, "/backups/")
	if !ok || !backupIDPattern.MatchString(id) {
		return nil, nil, status.Errorf(codes.InvalidArgument, "Invalid backup name %q.", name)
	}
	project, err := parseLocation(parent)
	if err != nil {
		return nil, nil, err
	}
	db, err := a.s.db(project)
	if err != nil {
		return nil, nil, err
	}
	b := &adminpb.Backup{}
	found, err := load(db, "fs_backups", name, b)
	if err == nil && (!found || !b.GetExpireTime().AsTime().After(a.s.opts.Now())) {
		err = status.Errorf(codes.NotFound, "Backup %s does not exist.", name)
	}
	return db, b, err
}

func (a *adminServer) GetBackup(_ context.Context, r *adminpb.GetBackupRequest) (*adminpb.Backup, error) {
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	_, b, err := a.loadBackup(r.GetName())
	return b, err
}

func (a *adminServer) ListBackups(_ context.Context, r *adminpb.ListBackupsRequest) (*adminpb.ListBackupsResponse, error) {
	project, err := parseLocation(r.GetParent())
	if err != nil {
		return nil, err
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, err := a.s.db(project)
	if err != nil {
		return nil, err
	}
	backups, err := allBackups(db, project)
	if err != nil {
		return nil, err
	}
	var uid string
	if filter := strings.TrimSpace(r.GetFilter()); filter != "" {
		field, value, ok := strings.Cut(filter, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(field), "database_uid") {
			return nil, status.Error(codes.InvalidArgument, "Backups can be filtered by database_uid using equality.")
		}
		uid = strings.Trim(strings.TrimSpace(value), "\"'")
		if uid == "" {
			return nil, status.Error(codes.InvalidArgument, "The database_uid filter needs a value.")
		}
	}
	out := &adminpb.ListBackupsResponse{}
	for _, b := range backups {
		if uid != "" && !strings.EqualFold(uid, b.GetDatabaseUid()) {
			continue
		}
		parent, _, _ := strings.Cut(b.Name, "/backups/")
		if (parent == r.GetParent() || r.GetParent() == "projects/"+project+"/locations/-") && b.GetExpireTime().AsTime().After(a.s.opts.Now()) {
			out.Backups = append(out.Backups, b)
		}
	}
	return out, nil
}

func allBackups(db *sql.DB, project string) ([]*adminpb.Backup, error) {
	return list(db, "fs_backups", "projects/"+project+"/locations/", func() *adminpb.Backup { return &adminpb.Backup{} })
}

func (a *adminServer) DeleteBackup(_ context.Context, r *adminpb.DeleteBackupRequest) (*emptypb.Empty, error) {
	a.s.tickMu.Lock()
	defer a.s.tickMu.Unlock()
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, b, err := a.loadBackup(r.GetName())
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, a.s.deleteBackup(db, b)
}

func (s *Service) backupDir(name string) string {
	parts := strings.Split(name, "/")
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, parts[1]), "firestore-backups", parts[5])
}

func (s *Service) deleteBackup(db *sql.DB, b *adminpb.Backup) error {
	if err := os.RemoveAll(s.backupDir(b.Name)); err != nil {
		return err
	}
	_, err := db.Exec(`DELETE FROM fs_backups WHERE name = ?`, b.Name)
	return err
}

// scheduledTime returns the most recent UTC time scheduled for a backup.
func scheduledTime(schedule *adminpb.BackupSchedule, now time.Time) time.Time {
	now = now.UTC().Truncate(24 * time.Hour)
	if recurrence := schedule.GetWeeklyRecurrence(); recurrence != nil {
		days := (int(now.Weekday()) - int(recurrence.GetDay()) + 7) % 7
		now = now.AddDate(0, 0, -days)
	}
	return now
}

func (s *Service) runSchedules(ctx context.Context, db *sql.DB, project string) error {
	now := s.opts.Now()
	backups, err := allBackups(db, project)
	if err != nil {
		return err
	}
	for _, b := range backups {
		if !b.GetExpireTime().AsTime().After(now) {
			if err := s.deleteBackup(db, b); err != nil {
				return err
			}
		}
	}
	schedules, err := list(db, "fs_schedules", "projects/"+project+"/", func() *adminpb.BackupSchedule { return &adminpb.BackupSchedule{} })
	if err != nil {
		return err
	}
	for _, schedule := range schedules {
		due := scheduledTime(schedule, now)
		if !due.After(schedule.GetCreateTime().AsTime()) {
			continue
		}
		var previous int64
		err := db.QueryRow(`SELECT snapshot FROM fs_backup_runs WHERE name = ?`, schedule.Name).Scan(&previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if previous >= due.Unix() {
			continue
		}
		if err := s.takeBackup(ctx, db, schedule, now, due); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) takeBackup(ctx context.Context, db *sql.DB, schedule *adminpb.BackupSchedule, now, due time.Time) error {
	database, _, _ := strings.Cut(schedule.Name, "/backupSchedules/")
	d, err := s.transferDatabase(database)
	if err != nil {
		return err
	}
	indexes, err := list(db, "fs_indexes", database+"/collectionGroups/", func() *adminpb.Index { return &adminpb.Index{} })
	if err != nil {
		return err
	}
	fields, err := list(db, "fs_fields", database+"/collectionGroups/", func() *adminpb.Field { return &adminpb.Field{} })
	if err != nil {
		return err
	}
	project, _ := parseDatabase(database)
	backup := &adminpb.Backup{
		Name:     "projects/" + project + "/locations/" + d.GetLocationId() + "/backups/" + randomUUID(),
		Database: database, DatabaseUid: d.GetUid(), SnapshotTime: timestamppb.New(now),
		ExpireTime: timestamppb.New(now.Add(schedule.GetRetention().AsDuration())), State: adminpb.Backup_READY,
	}
	dir := s.backupDir(backup.Name)
	if err := s.exportSnapshot(ctx, d, dir, "backup"); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(dir)
		}
	}()
	if err := writeBackupConfig(dir, d, indexes, fields); err != nil {
		return err
	}
	backup.Stats = &adminpb.Backup_Stats{IndexCount: int64(len(indexes))}
	if err := filepath.WalkDir(filepath.Join(dir, "backup"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			backup.Stats.SizeBytes += info.Size()
		}
		return err
	}); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := save(tx, "fs_backups", backup.Name, backup); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO fs_backup_runs (name, snapshot) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET snapshot = excluded.snapshot`, schedule.Name, due.Unix()); err != nil {
		return err
	}
	err = tx.Commit()
	committed = err == nil
	return err
}

type backupConfig struct {
	Database json.RawMessage
	Indexes  []json.RawMessage
	Fields   []json.RawMessage
}

func writeBackupConfig(dir string, database *adminpb.Database, indexes []*adminpb.Index, fields []*adminpb.Field) error {
	config := &backupConfig{}
	var err error
	config.Database, err = protojson.Marshal(database)
	if err != nil {
		return err
	}
	for _, idx := range indexes {
		if idx.GetState() == adminpb.Index_NEEDS_REPAIR {
			continue
		}
		data, err := protojson.Marshal(idx)
		if err != nil {
			return err
		}
		config.Indexes = append(config.Indexes, data)
	}
	for _, field := range fields {
		if field.GetIndexConfig() == nil || field.GetIndexConfig().GetUsesAncestorConfig() {
			continue
		}
		field.TtlConfig = nil
		data, err := protojson.Marshal(field)
		if err != nil {
			return err
		}
		config.Fields = append(config.Fields, data)
	}
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "configuration.json"), data, 0o600)
}

func (a *adminServer) RestoreDatabase(_ context.Context, r *adminpb.RestoreDatabaseRequest) (*longrunningpb.Operation, error) {
	project, err := parseLocation(r.GetParent())
	if err != nil {
		return nil, err
	}
	database := "projects/" + project + "/databases/" + r.GetDatabaseId()
	if _, err := parseDatabase(database); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(r.GetBackup(), r.GetParent()+"/backups/") {
		return nil, status.Error(codes.InvalidArgument, "The backup must be in the destination location.")
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	db, _, err := a.loadBackup(r.GetBackup())
	if err != nil {
		return nil, err
	}
	if found, err := load(db, "fs_databases", database, &adminpb.Database{}); err != nil {
		return nil, err
	} else if found || a.s.seen[database] {
		return nil, status.Errorf(codes.AlreadyExists, "Database %s already exists.", databaseID(database))
	}
	if err := checkPendingRestore(db, database); err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	op, err := a.startOp(tx, database, &adminpb.RestoreDatabaseMetadata{
		StartTime: timestamppb.New(a.s.opts.Now()), OperationState: adminpb.OperationState_PROCESSING,
		Database: database, Backup: r.GetBackup(),
	})
	if err != nil {
		return nil, err
	}
	if err := save(tx, "fs_restore_requests", op.Name, r); err != nil {
		return nil, err
	}
	return op, tx.Commit()
}

func checkPendingRestore(db *sql.DB, database string) error {
	var pending bool
	prefix := database + "/operations/"
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM fs_restore_requests r JOIN fs_operations o ON r.name=o.name
		WHERE substr(r.name,1,length(?)) = ? AND coalesce(json_extract(o.spec, '$.done'), 0) = 0)`,
		prefix, prefix).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return status.Errorf(codes.AlreadyExists, "Database %s is being restored.", databaseID(database))
	}
	return nil
}

func (s *Service) restoreDatabase(ctx context.Context, database, operation string, md *adminpb.RestoreDatabaseMetadata) (*adminpb.Database, error) {
	s.mu.Lock()
	db, backup, err := s.loadBackup(md.GetBackup())
	if err == nil {
		var found bool
		found, err = load(db, "fs_databases", database, &adminpb.Database{})
		if found || s.seen[database] {
			err = status.Errorf(codes.AlreadyExists, "Database %s already exists.", databaseID(database))
		}
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	request := &adminpb.RestoreDatabaseRequest{}
	if _, err := load(db, "fs_restore_requests", operation, request); err != nil {
		return nil, err
	}
	backupDir := s.backupDir(backup.GetName())
	source := &adminpb.Database{LocationId: strings.Split(md.GetBackup(), "/")[3]}
	var config backupConfig
	raw, err := os.ReadFile(filepath.Join(backupDir, "configuration.json"))
	if err == nil {
		if err := json.Unmarshal(raw, &config); err != nil {
			return nil, err
		}
		if err := protojson.Unmarshal(config.Database, source); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	d := s.newDatabase(database, &adminpb.Database{
		Type: source.GetType(), LocationId: source.GetLocationId(), DatabaseEdition: source.GetDatabaseEdition(),
		ConcurrencyMode: source.GetConcurrencyMode(), Tags: request.GetTags(),
	})
	switch encryption := request.GetEncryptionConfig(); {
	case encryption.GetCustomerManagedEncryption() != nil:
		d.CmekConfig = &adminpb.Database_CmekConfig{KmsKeyName: encryption.GetCustomerManagedEncryption().GetKmsKeyName()}
	case encryption.GetGoogleDefaultEncryption() == nil:
		d.CmekConfig = source.GetCmekConfig()
	}
	d.Etag = ""
	d.Etag = etag(d)
	dir, err := os.MkdirTemp(s.stateDir, "firestore-restore-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	root := filepath.Join(dir, "backup")
	if err := os.CopyFS(root, os.DirFS(filepath.Join(backupDir, "backup"))); err != nil {
		return nil, err
	}
	project, _ := parseDatabase(database)
	if err := emulatorexport.Rewrite(root, project, databaseID(database), nil); err != nil {
		return nil, err
	}
	if err := s.importSnapshot(ctx, d, filepath.Join(root, "backup"+emulatorexport.MetadataSuffix)); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.putDatabase(tx, d); err != nil {
		return nil, err
	}
	for _, data := range config.Indexes {
		index := &adminpb.Index{}
		if err := protojson.Unmarshal(data, index); err != nil {
			return nil, err
		}
		index.Name = database + strings.TrimPrefix(index.Name, backup.Database)
		index.State = adminpb.Index_READY
		if err := save(tx, "fs_indexes", index.Name, index); err != nil {
			return nil, err
		}
	}
	for _, data := range config.Fields {
		field := &adminpb.Field{}
		if err := protojson.Unmarshal(data, field); err != nil {
			return nil, err
		}
		field.Name = database + strings.TrimPrefix(field.Name, backup.Database)
		if err := save(tx, "fs_fields", field.Name, field); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if d.GetType() != adminpb.Database_DATASTORE_MODE {
		s.seen[database] = true
		s.dirty[database] = true
	}
	return d, nil
}
