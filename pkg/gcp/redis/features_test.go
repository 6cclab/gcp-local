package redis

import (
	"testing"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/genproto/googleapis/type/dayofweek"
	"google.golang.org/genproto/googleapis/type/timeofday"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestNextMaintenanceWindow(t *testing.T) {
	window := &redispb.WeeklyMaintenanceWindow{Day: dayofweek.DayOfWeek_MONDAY, StartTime: &timeofday.TimeOfDay{Hours: 3, Minutes: 30}}
	for _, tt := range []struct{ now, want string }{
		{"2026-12-06T23:30:00-03:00", "2026-12-07T03:30:00Z"},
		{"2026-12-07T03:30:00Z", "2026-12-14T03:30:00Z"},
		{"2026-12-07T03:31:00Z", "2026-12-14T03:30:00Z"},
	} {
		now, _ := time.Parse(time.RFC3339, tt.now)
		if got := nextMaintenanceWindow(now, window).Format(time.RFC3339); got != tt.want {
			t.Errorf("next window after %s = %s, want %s", tt.now, got, tt.want)
		}
	}
}

func TestRDBCompatibility(t *testing.T) {
	for _, tt := range []struct {
		format           int
		producer, target string
		want             bool
	}{
		{11, "7.2.8", "REDIS_7_2", true},
		{10, "7.0.15", "REDIS_7_2", true},
		{11, "", "REDIS_7_0", false},
		{9, "6.2.20", "REDIS_5_0", false},
		{9, "5.0.14", "REDIS_6_X", true},
		{7, "", "REDIS_3_2", true},
		{0, "", "REDIS_3_2", false},
	} {
		if got := rdbCompatible(tt.format, tt.producer, tt.target); got != tt.want {
			t.Errorf("rdbCompatible(%d, %q, %q) = %v, want %v", tt.format, tt.producer, tt.target, got, tt.want)
		}
	}
}

func TestMemoryReservation(t *testing.T) {
	for _, tt := range []struct {
		tier     redispb.Instance_Tier
		override string
		want     int64
	}{
		{redispb.Instance_BASIC, "", 2 << 30},
		{redispb.Instance_STANDARD_HA, "", 1932735283},
		{redispb.Instance_STANDARD_HA, "1.5", 1610612736},
		{redispb.Instance_STANDARD_HA, "2", 1932735283},
	} {
		if got := memoryLimit(2, tt.tier, tt.override); got != tt.want {
			t.Errorf("memoryLimit(2, %v, %q) = %d, want %d", tt.tier, tt.override, got, tt.want)
		}
	}
}

func TestMaintenanceUsesServiceClock(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, time.December, 5, 12, 0, 0, 0, time.UTC)
	e.svc.opts.Now = func() time.Time { return now }
	inst := e.create("cache", &redispb.Instance{
		MemorySizeGb: 1,
		MaintenancePolicy: &redispb.MaintenancePolicy{WeeklyMaintenanceWindow: []*redispb.WeeklyMaintenanceWindow{{
			Day: dayofweek.DayOfWeek_MONDAY, StartTime: &timeofday.TimeOfDay{Hours: 3},
		}}},
	})
	wantStart := time.Date(2026, time.December, 7, 3, 0, 0, 0, time.UTC)
	if !inst.GetMaintenanceSchedule().GetStartTime().AsTime().Equal(wantStart) {
		t.Fatalf("initial maintenance schedule: %v", inst.MaintenanceSchedule)
	}
	_, err := e.client.RescheduleMaintenance(e.ctx, &redispb.RescheduleMaintenanceRequest{
		Name: inst.Name, RescheduleType: redispb.RescheduleMaintenanceRequest_SPECIFIC_TIME,
		ScheduleTime: timestamppb.New(wantStart.Add(8 * 24 * time.Hour)),
	})
	wantCode(t, err, codes.InvalidArgument, "deadline")

	move, err := e.client.RescheduleMaintenance(e.ctx, &redispb.RescheduleMaintenanceRequest{
		Name: inst.Name, RescheduleType: redispb.RescheduleMaintenanceRequest_NEXT_AVAILABLE_WINDOW,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res := e.done(move.Name()); res.GetError() != nil {
		t.Fatal(res.GetError())
	}
	now = wantStart.Add(maintenanceWeek - time.Minute)
	e.svc.Tick()
	if got := e.get(inst.Name); got.MaintenanceVersion != inst.MaintenanceVersion || got.State != redispb.Instance_READY {
		t.Fatalf("maintenance started early: %v", got)
	}
	now = now.Add(time.Minute)
	e.svc.Tick()
	ops, err := e.svc.ListOperations(e.ctx, &longrunningpb.ListOperationsRequest{Name: loc})
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range ops.Operations {
		if op.Name != move.Name() {
			e.done(op.Name)
		}
	}
	got := e.get(inst.Name)
	if got.MaintenanceVersion != inst.AvailableMaintenanceVersions[0] ||
		!got.GetMaintenanceSchedule().GetStartTime().AsTime().Equal(now.Add(maintenanceWeek)) {
		t.Fatalf("maintenance did not advance the version and schedule: %v", got)
	}
}
