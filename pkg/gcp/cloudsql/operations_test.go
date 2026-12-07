package cloudsql

import (
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestDatabaseFlagArguments(t *testing.T) {
	flag := func(k, v string) spec { return spec{"name": k, "value": v} }
	for _, test := range []struct {
		name, version string
		flags         []any
		want          []string
	}{
		{"postgres", "POSTGRES_12", []any{flag("work_mem", "4096"), flag("cloudsql.iam_authentication", "on")}, []string{"-c", "work_mem=4096"}},
		{"mysql", "MYSQL_8_4", []any{flag("slow_query_log", "off")}, []string{"--slow_query_log=off"}},
		{"range", "POSTGRES_17", []any{flag("max_connections", "0")}, nil},
		{"unknown", "MYSQL_8_0", []any{flag("work_mem", "4096")}, nil},
		{"duplicate", "POSTGRES_16", []any{flag("work_mem", "4096"), flag("work_mem", "4096")}, nil},
		{"boolean", "MYSQL_8_0", []any{flag("slow_query_log", "yes")}, nil},
		{"string", "MYSQL_5_7", []any{flag("character_set_server", "utf8mb4;sh")}, nil},
		{"logical decoding", "POSTGRES_15", []any{flag("cloudsql.logical_decoding", "on"), flag("log_connections", "on")}, []string{"-c", "wal_level=logical", "-c", "log_connections=on"}},
		{"logical decoding off", "POSTGRES_15", []any{flag("cloudsql.logical_decoding", "off")}, []string{}},
		{"free string", "MYSQL_8_0", []any{flag("default_time_zone", "+00:00"), flag("collation_server", "utf8mb4_unicode_ci")}, []string{"--default_time_zone=+00:00", "--collation_server=utf8mb4_unicode_ci"}},
		{"free string with a space", "MYSQL_8_0", []any{flag("default_time_zone", "+00:00 --skip-grant-tables")}, nil},
		{"packet size", "MYSQL_8_0", []any{flag("max_allowed_packet", "1073741824"), flag("binlog_row_image", "full")}, []string{"--max_allowed_packet=1073741824", "--binlog_row_image=full"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := flagArguments(test.version, test.flags)
			if test.want == nil {
				if err == nil {
					t.Fatal("invalid flag was accepted")
				}
				return
			}
			if err != nil || (len(got) > 0 || len(test.want) > 0) && !reflect.DeepEqual(got, test.want) {
				t.Fatalf("got %v, %v; want %v", got, err, test.want)
			}
		})
	}
}

func TestBackupSchedule(t *testing.T) {
	now := time.Date(2026, 3, 8, 0, 30, 0, 0, time.FixedZone("local", -5*3600))
	settings := spec{"backupConfiguration": spec{"enabled": true, "startTime": "06:00"}}
	window, err := backupSchedule(settings, now)
	if err != nil || window.Format(time.RFC3339) != "2026-03-07T06:00:00Z" {
		t.Fatalf("previous window: %v, %v", window, err)
	}
	window, err = backupSchedule(settings, now.Add(30*time.Minute))
	if err != nil || window.Format(time.RFC3339) != "2026-03-08T06:00:00Z" {
		t.Fatalf("current window: %v, %v", window, err)
	}
	window, err = backupSchedule(nil, now)
	if err != nil || !window.IsZero() {
		t.Fatalf("disabled: %v, %v", window, err)
	}
	if _, err = backupSchedule(spec{"backupConfiguration": spec{"startTime": "24:01"}}, now); err == nil {
		t.Fatal("invalid start time was accepted")
	}
}

func TestVersionImages(t *testing.T) {
	for version, image := range map[string]string{
		"POSTGRES_12": "postgres:12.22", "POSTGRES_13": "postgres:13.23", "POSTGRES_14": "postgres:14.23",
		"POSTGRES_15": "postgres:15.18", "POSTGRES_16": "postgres:16.14", "POSTGRES_17": "postgres:17.12",
		"MYSQL_5_7": "mysql:5.7.44", "MYSQL_8_0": "mysql:8.0.46", "MYSQL_8_4": "mysql:8.4.9",
		"SQLSERVER_2022_STANDARD": "mcr.microsoft.com/mssql/server:2022-CU24-ubuntu-22.04",
	} {
		if got := versions[version].image; got != image {
			t.Errorf("%s: got %q, want %q", version, got, image)
		}
	}
}

func TestDeletedNameReservation(t *testing.T) {
	e := newEnv(t)
	now := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(now.Unix())
	e.svc.opts.Now = func() time.Time { return time.Unix(clock.Load(), 0) }
	e.create("reserved", "POSTGRES_16")
	e.done(e.api.Instances.Delete(project, "reserved").Do())
	_, err := e.svc.createInstance(project, spec{"name": "reserved", "settings": spec{"tier": "db-f1-micro"}})
	if u, ok := err.(*userError); !ok || u.Code != 409 {
		t.Fatalf("reserved name: %v", err)
	}
	clock.Store(now.AddDate(0, 0, 7).Unix())
	e.create("reserved", "POSTGRES_16")
}
