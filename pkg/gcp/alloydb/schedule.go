package alloydb

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/genproto/googleapis/type/dayofweek"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

func checkBackupConfig(cluster *alloydbpb.Cluster) error {
	days := cluster.GetContinuousBackupConfig().GetRecoveryWindowDays()
	if days < 0 || days > 35 {
		return status.Error(codes.InvalidArgument, "recovery_window_days must be between 1 and 35.")
	}
	policy := cluster.GetAutomatedBackupPolicy()
	if window := policy.GetBackupWindow(); window != nil && (!window.IsValid() || window.AsDuration() < 5*time.Minute || window.AsDuration() > 24*time.Hour) {
		return status.Error(codes.InvalidArgument, "backup_window must be between 5 minutes and 24 hours.")
	}
	for _, day := range policy.GetWeeklySchedule().GetDaysOfWeek() {
		if day < dayofweek.DayOfWeek_MONDAY || day > dayofweek.DayOfWeek_SUNDAY {
			return status.Error(codes.InvalidArgument, "The backup schedule contains an invalid day of the week.")
		}
	}
	for _, start := range policy.GetWeeklySchedule().GetStartTimes() {
		if start.GetHours() < 0 || start.GetHours() > 23 || start.GetMinutes() != 0 ||
			start.GetSeconds() != 0 || start.GetNanos() != 0 {
			return status.Error(codes.InvalidArgument, "Backup start times must be whole hours of a UTC day.")
		}
	}
	if retention := policy.GetTimeBasedRetention().GetRetentionPeriod(); retention != nil && (!retention.IsValid() || retention.AsDuration() <= 0) {
		return status.Error(codes.InvalidArgument, "The backup retention period must be positive.")
	}
	if retention := policy.GetQuantityBasedRetention(); retention != nil && retention.GetCount() < 1 {
		return status.Error(codes.InvalidArgument, "The backup retention count must be positive.")
	}
	return nil
}

func scheduledBackup(now time.Time, policy *alloydbpb.AutomatedBackupPolicy) time.Time {
	if policy == nil || (policy.Enabled != nil && !policy.GetEnabled()) {
		return time.Time{}
	}
	now = now.UTC()
	today := now.Truncate(24 * time.Hour)
	window := time.Hour
	if d := policy.GetBackupWindow(); d != nil {
		window = d.AsDuration()
	}
	schedule := policy.GetWeeklySchedule()
	var latest time.Time
	for _, date := range []time.Time{today.AddDate(0, 0, -1), today} {
		weekday := dayofweek.DayOfWeek(date.Weekday())
		if date.Weekday() == time.Sunday {
			weekday = dayofweek.DayOfWeek_SUNDAY
		}
		if days := schedule.GetDaysOfWeek(); len(days) != 0 && !slices.Contains(days, weekday) {
			continue
		}
		consider := func(start time.Time) {
			if !now.Before(start) && now.Before(start.Add(window)) && start.After(latest) {
				latest = start
			}
		}
		if len(schedule.GetStartTimes()) == 0 {
			consider(date)
		}
		for _, t := range schedule.GetStartTimes() {
			consider(date.Add(time.Duration(t.GetHours())*time.Hour + time.Duration(t.GetMinutes())*time.Minute))
		}
	}
	return latest
}

func recoveryEarliest(now, base time.Time, days int32) time.Time {
	if days == 0 {
		days = 14
	}
	return maxTime(base, now.AddDate(0, 0, -int(days)))
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func inRecoveryWindow(now, base, target time.Time, days int32) bool {
	return !base.IsZero() && !target.Before(recoveryEarliest(now, base, days)) && !target.After(now)
}

// Tick starts due scheduled backups and expires retained automatic backups.
func (s *Service) Tick() error {
	now := s.opts.Now()
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	for _, project := range projects {
		if err := s.tickProject(project, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) tickProject(project string, now time.Time) error {
	s.mu.Lock()
	db, err := s.db(project)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	clusters, err := s.listClustersLocked(db, "")
	if err == nil {
		err = s.expireBackupsLocked(project, now)
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	var failures []error
	for _, row := range clusters {
		cluster := row.c
		if cluster.GetClusterType() != alloydbpb.Cluster_PRIMARY {
			continue
		}
		policy := cluster.GetAutomatedBackupPolicy()
		due := scheduledBackup(now, policy)
		if due.IsZero() || due.Before(cluster.GetCreateTime().AsTime()) {
			continue
		}
		n, err := parseCluster(cluster.Name)
		if err != nil {
			return err
		}
		id := "auto-" + strings.ReplaceAll(cluster.Uid, "-", "") + "-" + strconv.FormatInt(due.Unix(), 36)
		b := &alloydbpb.Backup{ClusterName: cluster.Name}
		if count := policy.GetQuantityBasedRetention().GetCount(); count > 0 {
			b.ExpiryQuantity = &alloydbpb.Backup_QuantityBasedExpiry{RetentionCount: count}
		} else {
			retention := 14 * 24 * time.Hour
			if period := policy.GetTimeBasedRetention().GetRetentionPeriod(); period != nil {
				retention = period.AsDuration()
			}
			b.ExpiryTime = timestamppb.New(now.Add(retention))
		}
		_, err = s.createBackup(context.Background(), &alloydbpb.CreateBackupRequest{
			Parent: "projects/" + project + "/locations/" + n.Location, BackupId: id, Backup: b,
		}, true)
		if err != nil && status.Code(err) != codes.AlreadyExists && status.Code(err) != codes.FailedPrecondition {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *Service) expireBackupsLocked(project string, now time.Time) error {
	db, err := s.db(project)
	if err != nil {
		return err
	}
	backups, err := s.listBackupsLocked(db, "")
	if err != nil {
		return err
	}
	slices.SortFunc(backups, func(a, b *alloydbpb.Backup) int {
		return b.GetCreateTime().AsTime().Compare(a.GetCreateTime().AsTime())
	})
	count := map[string]int32{}
	for _, b := range backups {
		if b.Type != alloydbpb.Backup_AUTOMATED || (b.State != alloydbpb.Backup_READY && b.State != alloydbpb.Backup_FAILED) {
			continue
		}
		count[b.ClusterUid]++
		expired := (b.ExpiryTime != nil && !now.Before(b.ExpiryTime.AsTime())) ||
			(b.GetExpiryQuantity() != nil && count[b.ClusterUid] > b.GetExpiryQuantity().GetRetentionCount())
		if expired {
			name, err := parseBackup(b.Name)
			if err != nil {
				return err
			}
			if err := os.RemoveAll(s.backupDir(name)); err != nil {
				return err
			}
			if _, err := db.Exec("DELETE FROM alloydb_backups WHERE name = ?", b.Name); err != nil {
				return err
			}
		}
	}
	return nil
}
