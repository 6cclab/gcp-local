package spanner

import (
	"context"
	"database/sql"
	"log"
	"strings"
	"time"

	pb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/robfig/cron/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

var backupCron = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

func scheduleFor(spec *pb.BackupSchedule) (cron.Schedule, error) {
	retention := spec.GetRetentionDuration()
	if retention == nil || retention.CheckValid() != nil || retention.AsDuration() < 6*time.Hour || retention.AsDuration() > 366*24*time.Hour {
		return nil, status.Error(codes.InvalidArgument, "Backup retention must be between 6 hours and 366 days.")
	}
	cronSpec := spec.GetSpec().GetCronSpec()
	schedule, err := backupCron.Parse(cronSpec.GetText())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid backup schedule: %v", err)
	}
	cronSpec.TimeZone = "UTC"
	return schedule, nil
}

func (a *databaseAdmin) CreateBackupSchedule(ctx context.Context, r *pb.CreateBackupScheduleRequest) (*pb.BackupSchedule, error) {
	if r.GetBackupSchedule() == nil || !resourceID.MatchString(r.GetBackupScheduleId()) {
		return nil, status.Error(codes.InvalidArgument, "A backup schedule and its ID are required.")
	}
	if _, err := a.s.databases.GetDatabase(ctx, &pb.GetDatabaseRequest{Name: r.GetParent()}); err != nil {
		return nil, err
	}
	spec := proto.Clone(r.BackupSchedule).(*pb.BackupSchedule)
	spec.Name = r.Parent + "/backupSchedules/" + r.BackupScheduleId
	return a.s.storeSchedule(spec, false)
}

func (s *Service) storeSchedule(spec *pb.BackupSchedule, replace bool) (*pb.BackupSchedule, error) {
	schedule, err := scheduleFor(spec)
	if err != nil {
		return nil, err
	}
	db, err := s.resourceDB(spec.Name)
	if err != nil {
		return nil, err
	}
	raw, err := proto.Marshal(spec)
	if err != nil {
		return nil, err
	}
	next := schedule.Next(s.opts.Now().UTC()).UnixNano()
	if replace {
		result, err := db.Exec(`UPDATE proxy_resources SET spec=?,next_run=? WHERE name=?`, raw, next, spec.Name)
		if err != nil {
			return nil, err
		}
		if count, err := result.RowsAffected(); err != nil || count == 0 {
			return nil, status.Errorf(codes.NotFound, "Backup schedule %s not found.", spec.Name)
		}
		return spec, nil
	}
	result, err := db.Exec(`INSERT INTO proxy_resources(name,spec,next_run) VALUES(?,?,?) ON CONFLICT(name) DO NOTHING`, spec.Name, raw, next)
	if err != nil {
		return nil, err
	}
	if count, err := result.RowsAffected(); err != nil || count == 0 {
		return nil, status.Errorf(codes.AlreadyExists, "Backup schedule %s already exists.", spec.Name)
	}
	return spec, nil
}

func (a *databaseAdmin) GetBackupSchedule(_ context.Context, r *pb.GetBackupScheduleRequest) (*pb.BackupSchedule, error) {
	if !strings.Contains(r.GetName(), "/backupSchedules/") {
		return nil, status.Error(codes.InvalidArgument, "Invalid backup schedule name.")
	}
	db, err := a.s.resourceDB(r.GetName())
	if err != nil {
		return nil, err
	}
	spec := &pb.BackupSchedule{}
	return spec, gcplocal.ReadRecord(db, r.GetName(), spec, nil)
}

func (a *databaseAdmin) ListBackupSchedules(_ context.Context, r *pb.ListBackupSchedulesRequest) (*pb.ListBackupSchedulesResponse, error) {
	db, err := a.s.resourceDB(r.GetParent())
	if err != nil {
		return nil, err
	}
	items, err := gcplocal.ListRecords(db, r.GetParent()+"/backupSchedules/", func() *pb.BackupSchedule { return &pb.BackupSchedule{} })
	if err != nil {
		return nil, err
	}
	items, token, err := gcplocal.Page(r.GetPageSize(), r.GetPageToken(), items)
	return &pb.ListBackupSchedulesResponse{BackupSchedules: items, NextPageToken: token}, err
}

func (a *databaseAdmin) UpdateBackupSchedule(ctx context.Context, r *pb.UpdateBackupScheduleRequest) (*pb.BackupSchedule, error) {
	a.s.maintenanceMu.Lock()
	defer a.s.maintenanceMu.Unlock()
	spec, err := a.GetBackupSchedule(ctx, &pb.GetBackupScheduleRequest{Name: r.GetBackupSchedule().GetName()})
	if err != nil {
		return nil, err
	}
	if err := rest.ApplyMask(spec, r.BackupSchedule, r.GetUpdateMask().GetPaths(), "name"); err != nil {
		return nil, err
	}
	return a.s.storeSchedule(spec, true)
}

func (a *databaseAdmin) DeleteBackupSchedule(_ context.Context, r *pb.DeleteBackupScheduleRequest) (*emptypb.Empty, error) {
	a.s.maintenanceMu.Lock()
	defer a.s.maintenanceMu.Unlock()
	if !strings.Contains(r.GetName(), "/backupSchedules/") {
		return nil, status.Error(codes.InvalidArgument, "Invalid backup schedule name.")
	}
	db, err := a.s.resourceDB(r.GetName())
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, gcplocal.DeleteRecord(db, r.GetName())
}

// Tick expires backups and runs due schedules using the injected clock.
func (s *Service) Tick(ctx context.Context) error {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	now := s.opts.Now().UTC()
	for _, project := range projects {
		db, err := s.projectDB(project)
		if err != nil {
			return err
		}
		if err := gcplocal.PurgeExpired(db, now); err != nil {
			return err
		}
		if err := s.runSchedules(ctx, db, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) runSchedules(ctx context.Context, db *sql.DB, now time.Time) error {
	rows, err := db.QueryContext(ctx, `SELECT spec,next_run FROM proxy_resources WHERE next_run<=? AND instr(name, '/backupSchedules/')>0 ORDER BY next_run,name`, now.UnixNano())
	if err != nil {
		return err
	}
	type run struct {
		spec *pb.BackupSchedule
		at   int64
	}
	var due []run
	for rows.Next() {
		item := run{spec: &pb.BackupSchedule{}}
		var raw []byte
		if err := rows.Scan(&raw, &item.at); err != nil {
			rows.Close()
			return err
		}
		if err := proto.Unmarshal(raw, item.spec); err != nil {
			rows.Close()
			return err
		}
		due = append(due, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(due) == 0 {
		return err
	}
	if err := s.wait(ctx); err != nil {
		return err
	}
	for _, item := range due {
		database, id, _ := splitName(item.spec.Name)
		parent, databaseID, _ := splitName(database)
		schedule, err := scheduleFor(item.spec)
		if err != nil {
			return err
		}
		err = s.createBackup(ctx, &pb.CreateBackupRequest{
			Parent: parent, BackupId: "scheduled-" + databaseID + "-" + id + "-" + time.Unix(0, item.at).UTC().Format("20060102-150405"),
			Backup: &pb.Backup{Database: database, ExpireTime: timestamppb.New(now.Add(item.spec.RetentionDuration.AsDuration()))},
		})
		if code := status.Code(err); code != codes.OK && code != codes.AlreadyExists && code != codes.NotFound {
			log.Printf("spanner: run backup schedule %s: %v", item.spec.Name, err)
			continue
		}
		if _, err := db.Exec(`UPDATE proxy_resources SET next_run=? WHERE name=?`, schedule.Next(now).UnixNano(), item.spec.Name); err != nil {
			return err
		}
	}
	return nil
}
