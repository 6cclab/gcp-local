package cloudsql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/6cclab/stackyard/pkg/containers/dbserver"
)

func (s *Service) stopInstance(ctx context.Context, project, name string) error {
	if s.opts.Runtime == nil {
		return errors.New("the container runtime is unavailable")
	}
	s.mu.Lock()
	k := key(project, name)
	old := s.runs[k]
	delete(s.runs, k)
	s.mu.Unlock()
	if old != nil {
		old.cancel()
		<-old.ready
		if old.server != nil {
			old.server.Close()
		}
	}
	container := containerName(s.stateKey, project, name)
	if rt, ok := s.opts.Runtime.(interface {
		StopGraceful(context.Context, string) error
	}); ok {
		return rt.StopGraceful(ctx, container)
	}
	return s.opts.Runtime.Stop(ctx, container)
}

func (s *Service) startReplacement(project string, r *row) error {
	s.mu.Lock()
	run := s.launch(project, r, "", nil)
	s.mu.Unlock()
	<-run.ready
	return run.err
}

const replacementSchema = `
CREATE TABLE sql_data_replacements (
  name TEXT PRIMARY KEY,
  target_version TEXT NOT NULL
);
`

func (s *Service) recoverReplacement(ctx context.Context, db *sql.DB, project string, r *row) error {
	var version string
	err := db.QueryRow("SELECT target_version FROM sql_data_replacements WHERE name=?", r.name).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	dir := s.dataDir(project, r.name)
	data, saved := filepath.Join(dir, "data"), filepath.Join(dir, "data-before-restore")
	name := containerName(s.stateKey, project, r.name)
	if errors.Is(err, sql.ErrNoRows) {
		// Metadata was committed before the old volume could be removed.
		if _, err := os.Stat(saved); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return dbserver.Remove(ctx, s.opts.Runtime, name+"-old-data", saved, versions[str(r.spec, "databaseVersion")].image)
	}
	if _, err := os.Stat(saved); err == nil {
		if err = dbserver.Remove(ctx, s.opts.Runtime, name+"-new-data", data, versions[version].image); err != nil {
			return err
		}
		if err = os.Rename(saved, data); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err = db.Exec("DELETE FROM sql_data_replacements WHERE name=?", r.name)
	return err
}

// replaceData keeps a recovery record and the old volume until the new
// server and restored data are ready. The instance is reserved for this operation.
func (s *Service) replaceData(ctx context.Context, project string, old, next *row, load func(context.Context) error) error {
	s.mu.Lock()
	db, err := s.db(project)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err = s.recoverReplacement(ctx, db, project, old); err != nil {
		return err
	}
	if _, err = db.Exec("INSERT INTO sql_data_replacements(name,target_version) VALUES (?,?)", old.name, str(next.spec, "databaseVersion")); err != nil {
		return err
	}
	rollback := func(cause error) error {
		log.Printf("sql: %s: roll back data replacement: %v", key(project, old.name), cause)
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := s.stopInstance(cleanup, project, old.name); err != nil {
			return errors.Join(cause, err)
		}
		if err := s.recoverReplacement(cleanup, db, project, old); err != nil {
			return errors.Join(cause, err)
		}
		if ctx.Err() != nil {
			return cause
		}
		return errors.Join(cause, s.startReplacement(project, old))
	}
	if err = s.stopInstance(ctx, project, old.name); err != nil {
		return rollback(err)
	}
	dir := s.dataDir(project, old.name)
	if err = os.Rename(filepath.Join(dir, "data"), filepath.Join(dir, "data-before-restore")); err != nil {
		return rollback(err)
	}
	if err = s.startReplacement(project, next); err != nil {
		return rollback(err)
	}
	if err = load(ctx); err != nil {
		return rollback(err)
	}
	s.mu.Lock()
	err = s.commitReplacement(db, project, next)
	s.mu.Unlock()
	if err != nil {
		return rollback(err)
	}
	if err = s.recoverReplacement(context.WithoutCancel(ctx), db, project, next); err != nil {
		log.Printf("sql: %s: remove previous data after restore: %v", key(project, next.name), err)
	}
	return nil
}

func (s *Service) commitReplacement(db *sql.DB, project string, r *row) error {
	current, err := s.getLocked(project, r.name)
	if err != nil {
		return err
	}
	r.port = current.port
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.saveLocked(tx, r); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM sql_data_replacements WHERE name=?", r.name); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) recoverInterruptedOperations(db *sql.DB, project string) error {
	now := timestamp(s.opts.Now())
	message := "gcp-local stopped before the operation finished."
	if _, err := db.Exec(`UPDATE sql_operations
  SET spec=json_set(spec,'$.status','DONE','$.endTime',?,'$.error',json_object(
    'kind','sql#operationErrors','errors',json_array(json_object('code','INTERNAL_ERROR','message',?))))
  WHERE json_extract(spec,'$.status')='RUNNING'`, now, message); err != nil {
		return err
	}
	rows, err := db.Query(`SELECT id FROM sql_backups WHERE json_extract(spec,'$.status')='RUNNING'`)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return err
	}
	for _, id := range ids {
		file := s.backupFile(project, id)
		for _, p := range []string{file, file + ".partial"} {
			if err = os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove interrupted backup: %w", err)
			}
		}
		if _, err = db.Exec(`UPDATE sql_backups SET spec=json_set(spec,'$.status','FAILED','$.endTime',?,
    '$.error',json_object('code','INTERNAL_ERROR','message',?)) WHERE id=?`, now, message, id); err != nil {
			return err
		}
	}
	return nil
}

// applySettingsLocked only persists settings that started successfully.
func (s *Service) applySettingsLocked(project string, old *row, next spec, kind string) (spec, error) {
	target := *old
	target.spec = next
	return s.operationInstance(project, old.name, kind, func(ctx context.Context) error {
		if err := s.stopInstance(ctx, project, old.name); err != nil {
			return err
		}
		if err := s.startReplacement(project, &target); err != nil {
			if ctx.Err() != nil {
				return err
			}
			return errors.Join(err, s.startReplacement(project, old))
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		current, err := s.getLocked(project, old.name)
		if err != nil {
			return err
		}
		target.port = current.port
		db, err := s.db(project)
		if err != nil {
			return err
		}
		return s.saveLocked(db, &target)
	})
}

func (s *Service) upgradeLocked(project string, r *row, next spec) (spec, error) {
	if str(r.spec, "masterInstanceName") != "" || len(s.replicaNamesLocked(project, r.name)) != 0 {
		return nil, invalid("Remove the replica relationship before changing the database version.")
	}
	target := *r
	target.spec = next
	return s.operationInstance(project, r.name, "UPDATE", func(ctx context.Context) error {
		f, err := os.CreateTemp(s.stateDir, "sql-upgrade-*.sql")
		if err != nil {
			return err
		}
		f.Close()
		defer os.Remove(f.Name())
		if err = s.dumpFile(ctx, project, r, f.Name(), false); err != nil {
			return err
		}
		return s.replaceData(ctx, project, r, &target, func(ctx context.Context) error { return s.loadFile(ctx, project, &target, f.Name()) })
	})
}
