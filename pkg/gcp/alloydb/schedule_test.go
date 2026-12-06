package alloydb

import (
	"slices"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/genproto/googleapis/type/dayofweek"
	"google.golang.org/genproto/googleapis/type/timeofday"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestScheduledBackup(t *testing.T) {
	start := time.Date(2026, 12, 6, 23, 0, 0, 0, time.UTC) // Sunday
	policy := &alloydbpb.AutomatedBackupPolicy{
		BackupWindow: durationpb.New(2 * time.Hour),
		Schedule: &alloydbpb.AutomatedBackupPolicy_WeeklySchedule_{WeeklySchedule: &alloydbpb.AutomatedBackupPolicy_WeeklySchedule{
			DaysOfWeek: []dayofweek.DayOfWeek{dayofweek.DayOfWeek_SUNDAY},
			StartTimes: []*timeofday.TimeOfDay{{Hours: 23}},
		}},
	}
	for _, test := range []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"before", start.Add(-time.Minute), time.Time{}},
		{"start", start, start},
		{"next day", start.Add(90 * time.Minute), start},
		{"end", start.Add(2 * time.Hour), time.Time{}},
		{"next week", start.AddDate(0, 0, 7), start.AddDate(0, 0, 7)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := scheduledBackup(test.now, policy); !got.Equal(test.want) {
				t.Fatalf("schedule at %s = %s, want %s", test.now, got, test.want)
			}
		})
	}
	policy.Enabled = proto.Bool(false)
	if got := scheduledBackup(start, policy); !got.IsZero() {
		t.Fatalf("disabled schedule starts at %s", got)
	}
}

func TestRecoveryWindow(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	earliest := now.AddDate(0, 0, -7)
	oldBase := earliest.Add(-time.Hour)
	freshBase := now.Add(-time.Hour)
	for _, test := range []struct {
		name         string
		base, target time.Time
		want         bool
	}{
		{"missing base", time.Time{}, now, false},
		{"before window", oldBase, earliest.Add(-time.Nanosecond), false},
		{"earliest eligible", oldBase, earliest, true},
		{"before base", freshBase, freshBase.Add(-time.Nanosecond), false},
		{"base", freshBase, freshBase, true},
		{"now", oldBase, now, true},
		{"future", oldBase, now.Add(time.Nanosecond), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := inRecoveryWindow(now, test.base, test.target, 7); got != test.want {
				t.Fatalf("inRecoveryWindow = %v, want %v", got, test.want)
			}
		})
	}
}

func TestFlagValidation(t *testing.T) {
	args, err := flagArgs(map[string]string{"work_mem": "8MB", "log_min_duration_statement": "-1"})
	if err != nil || !slices.Equal(args, []string{"-c", "log_min_duration_statement=-1", "-c", "work_mem=8MB"}) {
		t.Fatalf("flag arguments = %v, %v", args, err)
	}
	for _, flags := range []map[string]string{
		{"work_mem": "63kB"},
		{"work_mem": "9223372036854775807GB"},
		{"log_min_duration_statement": "-2"},
		{"max_connections": "0"},
		{"archive_command": "false"},
	} {
		if _, err := flagArgs(flags); err == nil {
			t.Errorf("accepted flags %v", flags)
		}
	}
}
