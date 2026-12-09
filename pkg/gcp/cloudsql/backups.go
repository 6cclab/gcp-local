package cloudsql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const operationsSchema = `
CREATE TABLE sql_deleted_instances (name TEXT PRIMARY KEY, reserved_until INTEGER NOT NULL);
CREATE TABLE sql_backups (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  instance TEXT NOT NULL,
  window TEXT NOT NULL,
  spec TEXT NOT NULL
);
CREATE INDEX sql_backups_instance ON sql_backups(instance, window, id);
`

func backupSchedule(settings spec, now time.Time) (time.Time, error) {
	cfg, _ := settings["backupConfiguration"].(spec)
	start, err := time.Parse("15:04", orDefault(str(cfg, "startTime"), "00:00"))
	if err != nil {
		return time.Time{}, invalid("Invalid request: backup startTime must be HH:MM in UTC.")
	}
	enabled, _ := cfg["enabled"].(bool)
	if !enabled {
		return time.Time{}, nil
	}
	now = now.UTC()
	window := time.Date(now.Year(), now.Month(), now.Day(), start.Hour(), start.Minute(), 0, 0, time.UTC)
	if now.Before(window) {
		window = window.AddDate(0, 0, -1)
	}
	return window, nil
}

func (s *Service) registerBackups(inst string, route func(string, func(http.ResponseWriter, *http.Request) (any, error))) {
	base := inst + "/{instance}/backupRuns"
	route("POST "+base, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		req, err := body(r)
		if err != nil {
			return nil, err
		}
		project, name := r.PathValue("project"), r.PathValue("instance")
		s.mu.Lock()
		defer s.mu.Unlock()
		op, err := s.startBackupLocked(project, name, str(req, "description"), time.Time{})
		return s.operation(op, r), err
	})
	route("GET "+base, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		db, err := s.db(r.PathValue("project"))
		if err != nil {
			return nil, err
		}
		items, err := backupList(db, r.PathValue("instance"), "")
		return spec{"kind": "sql#backupRunsList", "items": items}, err
	})
	for _, method := range []string{"GET", "DELETE"} {
		route(method+" "+base+"/{backup}", func(_ http.ResponseWriter, r *http.Request) (any, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			project, name, id := r.PathValue("project"), r.PathValue("instance"), r.PathValue("backup")
			db, err := s.db(project)
			if err != nil {
				return nil, err
			}
			run, err := getBackup(db, name, id)
			if err != nil || method == "GET" {
				return run, err
			}
			if str(run, "status") == "RUNNING" || s.restarting[key(project, name)] {
				return nil, &userError{409, "operationInProgress", "The backup or instance is busy."}
			}
			if err = s.removeBackupLocked(db, project, valueInt(run["id"])); err != nil {
				return nil, err
			}
			op, err := s.newOpLocked(project, "DELETE_BACKUP", name, "DONE")
			return s.operation(op, r), err
		})
	}
}

func valueInt(x any) int64 {
	switch x := x.(type) {
	case string:
		v, _ := strconv.ParseInt(x, 10, 64)
		return v
	case float64:
		return int64(x)
	case int64:
		return x
	}
	return 0
}

func backupList(db *sql.DB, name, onlyType string) ([]spec, error) {
	rows, err := db.Query(`SELECT spec FROM sql_backups WHERE instance=? ORDER BY id DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []spec{}
	for rows.Next() {
		var raw string
		var item spec
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &item); err != nil {
			return nil, err
		}
		if onlyType == "" || str(item, "type") == onlyType {
			items = append(items, item)
		}
	}
	return items, rows.Err()
}

func getBackup(db *sql.DB, name, id string) (spec, error) {
	var raw string
	err := db.QueryRow(`SELECT spec FROM sql_backups WHERE instance=? AND id=?`, name, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &userError{404, "backupRunDoesNotExist", "The backup run does not exist."}
	}
	if err != nil {
		return nil, err
	}
	var item spec
	return item, json.Unmarshal([]byte(raw), &item)
}

func (s *Service) startBackupLocked(project, name, description string, window time.Time) (spec, error) {
	if err := s.instanceAvailableLocked(project, name); err != nil {
		return nil, err
	}
	r, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	if versions[str(r.spec, "databaseVersion")].engine == sqlServerEngine || str(r.spec, "masterInstanceName") != "" {
		return nil, invalid("Backups require a PostgreSQL or MySQL primary.")
	}
	db, _ := s.db(project)
	now := timestamp(s.opts.Now())
	kind, scheduled := "ON_DEMAND", ""
	if !window.IsZero() {
		kind, scheduled = "AUTOMATED", timestamp(window)
	}
	res, err := db.Exec(`INSERT INTO sql_backups(instance,window,spec) VALUES (?,?, '{}')`, name, scheduled)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	item := spec{"kind": "sql#backupRun", "id": strconv.FormatInt(id, 10), "instance": name, "status": "RUNNING", "type": kind,
		"description": description, "enqueuedTime": now, "startTime": now, "windowStartTime": orDefault(scheduled, now),
		"databaseVersion": str(r.spec, "databaseVersion"), "location": str(r.spec, "region")}
	save := func() error {
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		_, err = db.Exec(`UPDATE sql_backups SET spec=? WHERE id=?`, string(raw), id)
		return err
	}
	if err = save(); err != nil {
		return nil, err
	}
	op, err := s.operationInstance(project, name, "BACKUP_VOLUME", func(ctx context.Context) error {
		file := s.backupFile(project, id)
		err := os.MkdirAll(filepath.Dir(file), 0700)
		if err == nil {
			err = s.dumpFile(ctx, project, r, file+".partial", false)
		}
		if err == nil {
			err = os.Rename(file+".partial", file)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		item["status"] = "SUCCESSFUL"
		if err != nil {
			os.Remove(file + ".partial")
			item["status"] = "FAILED"
			item["error"] = spec{"code": "INTERNAL_ERROR", "message": err.Error()}
		}
		item["endTime"] = timestamp(s.opts.Now())
		return errors.Join(err, save())
	})
	if err != nil {
		db.Exec(`DELETE FROM sql_backups WHERE id=?`, id)
	}
	return op, err
}

func (s *Service) removeBackupLocked(db *sql.DB, project string, id int64) error {
	if err := os.Remove(s.backupFile(project, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err := db.Exec(`DELETE FROM sql_backups WHERE id=?`, id)
	return err
}

// Tick schedules at most one automated backup per instance in the current
// daily window and applies retention to successful automated backups.
// expiredBackups returns the IDs of the backups past the retention count:
// items are newest first, and once retained successful backups have been
// seen, every older one goes, whatever its status.
func expiredBackups(items []spec, retained int64) []int64 {
	var success int64
	var out []int64
	for _, item := range items {
		if str(item, "status") == "SUCCESSFUL" {
			success++
		}
		if success > retained {
			out = append(out, valueInt(item["id"]))
		}
	}
	return out
}

func (s *Service) Tick() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil
	}
	projects, err := gcplocal.ListProjects(s.stateDir)
	if err != nil {
		return err
	}
	now := s.opts.Now()
	for _, project := range projects {
		db, err := s.db(project)
		if err != nil {
			return err
		}
		instances, err := s.instances(db)
		if err != nil {
			return err
		}
		for _, r := range instances {
			run := s.runs[key(project, r.name)]
			if run == nil || !run.isReady() || s.instanceAvailableLocked(project, r.name) != nil || str(r.spec, "masterInstanceName") != "" || versions[str(r.spec, "databaseVersion")].engine == sqlServerEngine {
				continue
			}
			settings, _ := r.spec["settings"].(spec)
			window, err := backupSchedule(settings, now)
			if err != nil || window.IsZero() {
				continue
			}
			created, _ := time.Parse(time.RFC3339, str(r.spec, "createTime"))
			if window.Before(created) {
				continue
			}
			items, err := backupList(db, r.name, "AUTOMATED")
			if err != nil {
				return err
			}
			retained := valueInt(path(settings, "backupConfiguration", "backupRetentionSettings", "retainedBackups"))
			if retained < 1 {
				retained = 7
			}
			for _, id := range expiredBackups(items, retained) {
				if err := s.removeBackupLocked(db, project, id); err != nil {
					return err
				}
			}
			if len(items) == 0 || str(items[0], "windowStartTime") != timestamp(window) {
				if _, err = s.startBackupLocked(project, r.name, "", window); err != nil {
					log.Printf("sql: schedule backup for %s: %v", key(project, r.name), err)
				}
			}
		}
	}
	return nil
}

func (s *Service) restoreBackup(project, name string, req spec) (spec, error) {
	cfg, _ := req["restoreBackupContext"].(spec)
	fromProject := orDefault(str(cfg, "project"), project)
	fromName := orDefault(str(cfg, "instanceId"), name)
	id := strconv.FormatInt(valueInt(cfg["backupRunId"]), 10)
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(fromProject)
	if err != nil {
		return nil, err
	}
	item, err := getBackup(db, fromName, id)
	if err != nil {
		return nil, err
	}
	if str(item, "status") != "SUCCESSFUL" {
		return nil, invalid("The backup did not complete successfully.")
	}
	r, err := s.getLocked(project, name)
	if err != nil {
		return nil, err
	}
	if str(item, "databaseVersion") != str(r.spec, "databaseVersion") {
		return nil, invalid("The backup and target instance must use the same database version.")
	}
	if str(r.spec, "masterInstanceName") != "" || len(s.replicaNamesLocked(project, name)) != 0 {
		return nil, invalid("Remove the replica relationship before restoring a backup.")
	}
	f, err := os.Open(s.backupFile(fromProject, valueInt(item["id"])))
	if err != nil {
		return nil, err
	}
	op, err := s.operationInstance(project, name, "RESTORE_VOLUME", func(ctx context.Context) error {
		defer f.Close()
		return s.replaceData(ctx, project, r, r, func(ctx context.Context) error { return s.loadSQL(ctx, project, r, "", f, true) })
	})
	if err != nil {
		f.Close()
	}
	return op, err
}
