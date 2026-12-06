package storage

import (
	"database/sql"
	"errors"
	"sort"
	"strconv"
	"time"
)

func (s *Service) softBucket(name string, generation int64, restore bool) (*bucketRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation <= 0 {
		return nil, badRequest("required", "Required parameter: generation")
	}
	for project, db := range s.dbs {
		var hard int64
		var stored string
		err := db.QueryRow(`SELECT name,hard_delete_at FROM buckets WHERE original_name=? AND generation=?`, name, generation).Scan(&stored, &hard)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if hard <= micros(s.now()) {
			break
		}
		if restore {
			if _, taken := s.buckets[name]; taken {
				return nil, conflict("A live bucket with this name already exists.")
			}
			if err := restoreBucketRows(db, stored, name); err != nil {
				return nil, err
			}
			s.buckets[name] = project
			stored = name
		}
		return readBucket(db, project, stored)
	}
	return nil, bucketNotFound()
}

func (s *Service) listSoftBuckets(project string) ([]*bucketRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db := s.dbs[project]
	if db == nil {
		return nil, nil
	}
	rows, err := db.Query(`SELECT name FROM buckets WHERE hard_delete_at > ?`, micros(s.now()))
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	out := make([]*bucketRecord, 0, len(names))
	for _, name := range names {
		b, err := readBucket(db, project, name)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].Generation < out[j].Generation
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func moveBucketRows(tx *sql.Tx, from, to string) error {
	for _, table := range []string{"objects", "acl", "notifications", "folders", "anywhere_caches", "bulk_restore_operations"} {
		if _, err := tx.Exec(`UPDATE `+table+` SET bucket=? WHERE bucket=?`, to, from); err != nil {
			return err
		}
	}
	// A deleted bucket's resumable upload sessions cannot be resumed.
	if _, err := tx.Exec(`DELETE FROM uploads WHERE bucket=?`, from); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE iam_policies SET resource=? WHERE resource=?`, bucketPolicyName(to), bucketPolicyName(from))
	return err
}

func softDeleteBucket(db *sql.DB, name string, generation int64, now time.Time, retention time.Duration) error {
	stored := "~deleted-" + strconv.FormatInt(generation, 10)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`UPDATE buckets SET name=?,original_name=?,soft_deleted_at=?,hard_delete_at=MAX(?,COALESCE(
		(SELECT MAX(hard_delete_at) FROM objects WHERE bucket=?),0)) WHERE name=?`,
		stored, name, micros(now), micros(now.Add(retention)), name, name)
	if err != nil {
		return err
	}
	if err := moveBucketRows(tx, name, stored); err != nil {
		return err
	}
	return tx.Commit()
}

func restoreBucketRows(db *sql.DB, stored, name string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE buckets SET name=?,original_name=NULL,soft_deleted_at=NULL,hard_delete_at=NULL WHERE name=?`, name, stored); err != nil {
		return err
	}
	if err := moveBucketRows(tx, stored, name); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) purgeExpiredBucketsLocked() error {
	type expiredBucket struct{ stored, original string }
	for project, db := range s.dbs {
		rows, err := db.Query(`SELECT name,original_name FROM buckets WHERE hard_delete_at <= ?`, micros(s.now()))
		if err != nil {
			return err
		}
		var buckets []expiredBucket
		for rows.Next() {
			var b expiredBucket
			if err := rows.Scan(&b.stored, &b.original); err != nil {
				rows.Close()
				return err
			}
			buckets = append(buckets, b)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, b := range buckets {
			if err := s.hardDeleteBucketLocked(db, project, b.stored, b.original); err != nil {
				return err
			}
		}
	}
	return nil
}

func bucketBlobGenerations(db *sql.DB, bucket string) ([]int64, error) {
	rows, err := db.Query(`SELECT generation FROM objects WHERE bucket=?`, bucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var generations []int64
	for rows.Next() {
		var gen int64
		if err := rows.Scan(&gen); err != nil {
			return nil, err
		}
		generations = append(generations, gen)
	}
	return generations, rows.Err()
}
