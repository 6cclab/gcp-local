package s3

import (
	"context"
	"database/sql"
)

// CreateTableStore makes the bucket that holds an S3 Tables table's files. It
// is named ID--table-s3, belongs to the table's account and doesn't show in
// ListBuckets.
func (s *Service) CreateTableStore(ctx context.Context, account, region, name string) error {
	_, err := s.st.db.ExecContext(ctx, `INSERT INTO s3_buckets (name, account, region, created, kind) VALUES (?, ?, ?, ?, 'Table')`,
		name, account, region, s.now().UnixMilli())
	return err
}

// DeleteTableStore removes a table's bucket with everything in it.
func (s *Service) DeleteTableStore(ctx context.Context, name string) error {
	blobs, err := queryRows(ctx, s.st.db, `SELECT blob FROM s3_objects WHERE bucket = ?`, func(rows *sql.Rows) (string, error) {
		var blob string
		return blob, rows.Scan(&blob)
	}, name)
	if err != nil {
		return err
	}
	tx, err := s.st.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM s3_objects WHERE bucket = ?`, `DELETE FROM s3_configs WHERE bucket = ?`, `DELETE FROM s3_buckets WHERE name = ? AND kind = 'Table'`} {
		if _, err := tx.ExecContext(ctx, q, name); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.st.removeBlobs(blobs...)
	return nil
}
