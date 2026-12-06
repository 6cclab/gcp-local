package redis

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const maintenanceWeek = 7 * 24 * time.Hour

func nextMaintenanceWindow(now time.Time, w *redispb.WeeklyMaintenanceWindow) time.Time {
	now = now.UTC()
	day := (int(w.Day)%7 - int(now.Weekday()) + 7) % 7
	t := w.StartTime
	start := time.Date(now.Year(), now.Month(), now.Day()+day, int(t.Hours), int(t.Minutes), int(t.Seconds), int(t.Nanos), time.UTC)
	if !start.After(now) {
		start = start.Add(maintenanceWeek)
	}
	return start
}

func maintenanceSchedule(start, deadline time.Time) *redispb.MaintenanceSchedule {
	return &redispb.MaintenanceSchedule{
		StartTime: timestamppb.New(start), EndTime: timestamppb.New(start.Add(time.Hour)),
		ScheduleDeadlineTime: timestamppb.New(deadline), CanReschedule: true,
	}
}

func nextMaintenanceVersion(version string) string {
	n, _ := strconv.Atoi(strings.TrimPrefix(version, "local-"))
	return fmt.Sprintf("local-%d", n+1)
}

func prepareMaintenance(inst, cur *redispb.Instance, now time.Time) error {
	if cur == nil {
		inst.MaintenanceVersion = "local-1"
	}
	if inst.MaintenanceVersion == "" {
		inst.MaintenanceVersion = "local-1"
	}
	inst.AvailableMaintenanceVersions = []string{nextMaintenanceVersion(inst.MaintenanceVersion)}
	p := inst.MaintenancePolicy
	if p == nil {
		inst.MaintenanceSchedule = nil
		return nil
	}
	if len(p.Description) > 512 || len(p.WeeklyMaintenanceWindow) != 1 {
		return status.Error(codes.InvalidArgument, "Maintenance policy requires one weekly maintenance window and a description of at most 512 bytes.")
	}
	w := p.WeeklyMaintenanceWindow[0]
	t := w.GetStartTime()
	if w.GetDay() < 1 || w.GetDay() > 7 || t == nil || t.Hours < 0 || t.Hours > 23 ||
		t.Minutes < 0 || t.Minutes > 59 || t.Seconds < 0 || t.Seconds > 59 || t.Nanos < 0 || t.Nanos >= 1e9 {
		return status.Error(codes.InvalidArgument, "Specify a valid UTC start time and day for the maintenance window.")
	}
	w.Duration = durationpb.New(time.Hour)
	p.CreateTime, p.UpdateTime = timestamppb.New(now), timestamppb.New(now)
	if old := cur.GetMaintenancePolicy(); old != nil {
		p.CreateTime = old.CreateTime
		p.UpdateTime = old.UpdateTime
		if proto.Equal(p, old) && inst.MaintenanceSchedule != nil {
			return nil
		}
		p.UpdateTime = timestamppb.New(now)
	}
	start := nextMaintenanceWindow(now, w)
	inst.MaintenanceSchedule = maintenanceSchedule(start, start.Add(maintenanceWeek))
	return nil
}

func (s *Service) RescheduleMaintenance(_ context.Context, r *redispb.RescheduleMaintenanceRequest) (*longrunningpb.Operation, error) {
	n, err := parseInstanceName(r.GetName())
	if err != nil {
		return nil, err
	}
	mode, requested := r.GetRescheduleType(), r.GetScheduleTime()
	switch mode {
	case redispb.RescheduleMaintenanceRequest_IMMEDIATE, redispb.RescheduleMaintenanceRequest_NEXT_AVAILABLE_WINDOW:
		if requested != nil {
			return nil, status.Error(codes.InvalidArgument, "Schedule time is only allowed for SPECIFIC_TIME.")
		}
	case redispb.RescheduleMaintenanceRequest_SPECIFIC_TIME:
		if err := requested.CheckValid(); err != nil {
			return nil, status.Error(codes.InvalidArgument, "SPECIFIC_TIME requires a valid schedule time.")
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "Specify a reschedule type.")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	inst, auth, err := s.loadLocked(n)
	if err != nil {
		return nil, err
	}
	now, schedule := s.opts.Now(), inst.MaintenanceSchedule
	if inst.State != redispb.Instance_READY || schedule == nil || !schedule.CanReschedule ||
		schedule.StartTime.AsTime().Sub(now) < time.Hour {
		return nil, status.Error(codes.FailedPrecondition, "Maintenance can only be rescheduled at least one hour before the scheduled start time.")
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	if mode == redispb.RescheduleMaintenanceRequest_IMMEDIATE {
		return s.beginMaintenanceLocked(n, inst, auth)
	}
	start := nextMaintenanceWindow(schedule.StartTime.AsTime(), inst.MaintenancePolicy.WeeklyMaintenanceWindow[0])
	if mode == redispb.RescheduleMaintenanceRequest_SPECIFIC_TIME {
		start = requested.AsTime()
	}
	deadline := schedule.ScheduleDeadlineTime.AsTime()
	if !start.After(now) || start.After(deadline) {
		return nil, status.Error(codes.InvalidArgument, "The schedule time must be in the future and within the maintenance rescheduling deadline.")
	}
	// Store the reschedule count with the policy's current window. A new
	// policy or a completed maintenance starts with a fresh deadline.
	var count int
	err = db.QueryRow("SELECT count(*) FROM redis_maintenance_moves WHERE instance = ? AND deadline = ?", n.String(), deadline.Unix()).Scan(&count)
	if err != nil {
		return nil, err
	}
	nextDeadline := start.Add(maintenanceWeek)
	inst.MaintenanceSchedule = maintenanceSchedule(start, nextDeadline)
	inst.MaintenanceSchedule.CanReschedule = count == 0
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO redis_maintenance_moves(instance, deadline) VALUES (?, ?) ON CONFLICT(instance) DO UPDATE SET deadline=excluded.deadline", n.String(), nextDeadline.Unix()); err != nil {
		return nil, err
	}
	if err := saveLocked(tx, inst, auth); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.doneOpLocked(db, n, "rescheduleMaintenance", inst)
}

// Tick starts maintenance whose scheduled time has arrived on the service clock.
func (s *Service) Tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	now := s.opts.Now()
	for _, db := range s.dbs {
		insts, auths, err := s.listLocked(db, "")
		if err != nil {
			continue
		}
		for i, inst := range insts {
			if inst.State == redispb.Instance_READY && inst.MaintenanceSchedule != nil && !inst.MaintenanceSchedule.StartTime.AsTime().After(now) {
				n, err := parseInstanceName(inst.Name)
				if err == nil {
					s.beginMaintenanceLocked(n, inst, auths[i])
				}
			}
		}
	}
}

func (s *Service) beginMaintenanceLocked(n instanceName, inst *redispb.Instance, auth string) (*longrunningpb.Operation, error) {
	db, err := s.db(n.Project)
	if err != nil {
		return nil, err
	}
	op, err := s.newOpLocked(db, n, "rescheduleMaintenance")
	if err != nil {
		return nil, err
	}
	inst.State = redispb.Instance_MAINTENANCE
	if err := saveLocked(db, inst, auth); err != nil {
		return nil, err
	}
	runOp := cloneOperation(op)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_, err := s.client(inst).Do(s.ctx, serverAddr(inst), auth, "SAVE")
		if err == nil {
			_, err = s.launch(s.ctx, n, inst, auth)
			if err != nil {
				inst.State, inst.StatusMessage = redispb.Instance_REPAIRING, err.Error()
			}
		}
		if err == nil {
			inst.MaintenanceVersion = nextMaintenanceVersion(inst.MaintenanceVersion)
			inst.AvailableMaintenanceVersions = []string{nextMaintenanceVersion(inst.MaintenanceVersion)}
		}
		start := nextMaintenanceWindow(s.opts.Now(), inst.MaintenancePolicy.WeeklyMaintenanceWindow[0])
		inst.MaintenanceSchedule = maintenanceSchedule(start, start.Add(maintenanceWeek))
		s.completeWork(n, runOp, inst, auth, err)
	}()
	return op, nil
}
