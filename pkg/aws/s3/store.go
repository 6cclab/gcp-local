package s3

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/6cclab/stackyard/pkg/local"

	"github.com/google/uuid"
)

// Bucket names are global across accounts, as in AWS, so S3 keeps one
// database for every account, with each bucket's owner, rather than a
// database per account. Object bodies are files, one per object version,
// named by a random id: S3 keys can't all be file names ("a" next to "a/b").

var steps = []string{
	`CREATE TABLE s3_buckets (
		name TEXT PRIMARY KEY,
		account TEXT NOT NULL,
		region TEXT NOT NULL,
		created INTEGER NOT NULL,
		versioning TEXT NOT NULL DEFAULT '',
		object_lock INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE s3_configs (
		bucket TEXT NOT NULL,
		kind TEXT NOT NULL,
		body BLOB NOT NULL,
		PRIMARY KEY (bucket, kind)
	)`,
	`CREATE TABLE s3_objects (
		bucket TEXT NOT NULL,
		key TEXT NOT NULL,
		version_id TEXT NOT NULL,
		seq INTEGER NOT NULL,
		latest INTEGER NOT NULL,
		delete_marker INTEGER NOT NULL DEFAULT 0,
		size INTEGER NOT NULL DEFAULT 0,
		etag TEXT NOT NULL DEFAULT '',
		modified INTEGER NOT NULL,
		blob TEXT NOT NULL DEFAULT '',
		meta TEXT NOT NULL DEFAULT '{}',
		tags TEXT NOT NULL DEFAULT '{}',
		storage_class TEXT NOT NULL DEFAULT 'STANDARD',
		checksum_alg TEXT NOT NULL DEFAULT '',
		checksum TEXT NOT NULL DEFAULT '',
		checksum_type TEXT NOT NULL DEFAULT '',
		parts INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (bucket, key, version_id)
	)`,
	`CREATE INDEX s3_objects_latest ON s3_objects (bucket, latest, key)`,
	`CREATE TABLE s3_uploads (
		upload_id TEXT PRIMARY KEY,
		bucket TEXT NOT NULL,
		key TEXT NOT NULL,
		initiated INTEGER NOT NULL,
		meta TEXT NOT NULL DEFAULT '{}',
		tags TEXT NOT NULL DEFAULT '{}',
		storage_class TEXT NOT NULL DEFAULT 'STANDARD',
		checksum_alg TEXT NOT NULL DEFAULT '',
		checksum_type TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE s3_parts (
		upload_id TEXT NOT NULL,
		part_number INTEGER NOT NULL,
		size INTEGER NOT NULL,
		etag TEXT NOT NULL,
		modified INTEGER NOT NULL,
		blob TEXT NOT NULL,
		checksum TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (upload_id, part_number)
	)`,
	`ALTER TABLE s3_objects ADD COLUMN noncurrent_since INTEGER`,
	`UPDATE s3_objects AS old SET noncurrent_since = (
		SELECT modified FROM s3_objects AS newer WHERE newer.bucket = old.bucket AND newer.key = old.key
		AND newer.seq > old.seq ORDER BY newer.seq LIMIT 1
	) WHERE latest = 0`,
	`CREATE TABLE s3_access_points (
		name TEXT NOT NULL, account TEXT NOT NULL, region TEXT NOT NULL,
		bucket TEXT NOT NULL REFERENCES s3_buckets(name), bucket_account TEXT NOT NULL,
		created INTEGER NOT NULL, vpc TEXT NOT NULL,
		block_public_acls INTEGER NOT NULL, ignore_public_acls INTEGER NOT NULL,
		block_public_policy INTEGER NOT NULL, restrict_public_buckets INTEGER NOT NULL,
		policy TEXT NOT NULL, tags TEXT NOT NULL DEFAULT '{}',
		PRIMARY KEY (name, account, region)
	)`,
}

// store is S3's database and blob directory.
type store struct {
	db  *sql.DB
	dir string // blobs
}

func openStore(stateDir string) (*store, error) {
	dir := filepath.Join(stateDir, "s3")
	db, err := local.OpenDB(dir)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, "s3", append(steps[:len(steps):len(steps)], advancedSteps...)); err != nil {
		db.Close()
		return nil, err
	}
	blobs := filepath.Join(dir, "blobs")
	if err := os.MkdirAll(blobs, 0o755); err != nil {
		db.Close()
		return nil, err
	}
	return &store{db: db, dir: blobs}, nil
}

func (s *store) close() error { return s.db.Close() }

func (s *store) blobPath(id string) string {
	return filepath.Join(s.dir, id[:2], id)
}

// written is a body saved to a blob file.
type written struct {
	blob     string
	size     int64
	md5      []byte
	checksum string // base64, for alg; "" if none was asked for
}

// writeBlob streams r to a new blob file, computing its MD5 and, when alg is
// set, its checksum. The file is removed if anything fails.
func (s *store) writeBlob(r io.Reader, alg string) (written, error) {
	id := uuid.NewString()
	path := s.blobPath(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return written{}, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return written{}, err
	}
	sum := md5.New()
	hashes := []io.Writer{f, sum}
	var ck hash.Hash
	if alg != "" {
		if ck = newChecksum(alg); ck == nil {
			f.Close()
			os.Remove(f.Name())
			return written{}, invalidArgument("x-amz-checksum-algorithm %q isn't one S3 supports.", alg)
		}
		hashes = append(hashes, ck)
	}
	n, err := io.Copy(io.MultiWriter(hashes...), r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
		return written{}, err
	}
	w := written{blob: id, size: n, md5: sum.Sum(nil)}
	if ck != nil {
		w.checksum = encodeChecksum(ck)
	}
	return w, nil
}

func (s *store) removeBlobs(ids ...string) {
	for _, id := range ids {
		if id != "" {
			os.Remove(s.blobPath(id))
		}
	}
}

// bucket is a row of s3_buckets.
type bucket struct {
	Name       string
	Account    string
	Region     string
	Created    time.Time
	Versioning string // "", "Enabled" or "Suspended"
	ObjectLock bool
	Directory  bool // an Express One Zone directory bucket
}

func (s *store) bucket(ctx context.Context, q querier, name string) (*bucket, error) {
	var b bucket
	var created int64
	err := q.QueryRowContext(ctx, `SELECT name, account, region, created, versioning, object_lock, kind = 'Directory' FROM s3_buckets WHERE name = ?`, name).
		Scan(&b.Name, &b.Account, &b.Region, &created, &b.Versioning, &b.ObjectLock, &b.Directory)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noSuchBucket(name)
	}
	if err != nil {
		return nil, err
	}
	b.Created = time.UnixMilli(created).UTC()
	return &b, nil
}

type querier interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

func queryRows[T any](ctx context.Context, q querier, query string, scan func(*sql.Rows) (T, error), args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []T
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, value)
	}
	return result, rows.Err()
}

// object is a row of s3_objects: one version of a key, or a delete marker.
type object struct {
	Bucket       string
	Key          string
	VersionID    string
	Latest       bool
	DeleteMarker bool
	Size         int64
	ETag         string // quoted
	Modified     time.Time
	Blob         string
	Meta         map[string]string // stored headers: content-type, x-amz-meta-*, ...
	Tags         map[string]string
	StorageClass string
	ChecksumAlg  string
	Checksum     string
	ChecksumType string
	Parts        int
}

const objectColumns = `bucket, key, version_id, latest, delete_marker, size, etag, modified, blob, meta, tags, storage_class, checksum_alg, checksum, checksum_type, parts`

func scanObject(scan func(...any) error) (*object, error) {
	var o object
	var modified int64
	var meta, tags string
	if err := scan(&o.Bucket, &o.Key, &o.VersionID, &o.Latest, &o.DeleteMarker, &o.Size, &o.ETag, &modified, &o.Blob,
		&meta, &tags, &o.StorageClass, &o.ChecksumAlg, &o.Checksum, &o.ChecksumType, &o.Parts); err != nil {
		return nil, err
	}
	o.Modified = time.UnixMilli(modified).UTC()
	json.Unmarshal([]byte(meta), &o.Meta)
	json.Unmarshal([]byte(tags), &o.Tags)
	if o.Meta == nil {
		o.Meta = map[string]string{}
	}
	if o.Tags == nil {
		o.Tags = map[string]string{}
	}
	return &o, nil
}

// getObject finds a key's latest version, or a given version. A latest
// version that's a delete marker is NoSuchKey; asking for a delete marker
// by version is MethodNotAllowed, as in S3.
func (s *store) getObject(ctx context.Context, q querier, bucketName, key, versionID string) (*object, error) {
	var row *sql.Row
	if versionID == "" {
		row = q.QueryRowContext(ctx, `SELECT `+objectColumns+` FROM s3_objects WHERE bucket = ? AND key = ? AND latest = 1`, bucketName, key)
	} else {
		row = q.QueryRowContext(ctx, `SELECT `+objectColumns+` FROM s3_objects WHERE bucket = ? AND key = ? AND version_id = ?`, bucketName, key, versionID)
	}
	o, err := scanObject(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		if versionID != "" {
			return nil, noSuchVersion(key, versionID)
		}
		return nil, noSuchKey(key)
	}
	if err != nil {
		return nil, err
	}
	if o.DeleteMarker {
		if versionID == "" {
			e := noSuchKey(key)
			e.headers = map[string]string{"x-amz-delete-marker": "true", "x-amz-version-id": o.VersionID}
			return nil, e
		}
		e := s3Errorf(405, "MethodNotAllowed", "The specified method is not allowed against this resource.")
		e.headers = map[string]string{"x-amz-delete-marker": "true", "x-amz-version-id": o.VersionID}
		return nil, e
	}
	return o, nil
}

// putVersion adds o as the key's latest version. In a bucket that has never
// had versioning, or has it suspended, the version id is "null" and
// replaces the previous null version, whose blob is returned for removal
// once the transaction commits.
func (s *store) putVersion(ctx context.Context, tx *sql.Tx, b *bucket, o *object) (oldBlobs []string, err error) {
	if b.Directory && !o.DeleteMarker {
		o.StorageClass = directoryStorageClass
	}
	if b.Versioning == "Enabled" {
		o.VersionID = newVersionID()
	} else {
		o.VersionID = "null"
		var blob string
		err := tx.QueryRowContext(ctx, `SELECT blob FROM s3_objects WHERE bucket = ? AND key = ? AND version_id = 'null'`, b.Name, o.Key).Scan(&blob)
		if err == nil {
			oldBlobs = append(oldBlobs, blob)
			if _, err := tx.ExecContext(ctx, `DELETE FROM s3_objects WHERE bucket = ? AND key = ? AND version_id = 'null'`, b.Name, o.Key); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE s3_objects SET latest = 0, noncurrent_since = ? WHERE bucket = ? AND key = ? AND latest = 1`, o.Modified.UnixMilli(), b.Name, o.Key); err != nil {
		return nil, err
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) + 1 FROM s3_objects WHERE bucket = ? AND key = ?`, b.Name, o.Key).Scan(&seq); err != nil {
		return nil, err
	}
	meta, _ := json.Marshal(o.Meta)
	tags, _ := json.Marshal(o.Tags)
	o.Latest = true
	_, err = tx.ExecContext(ctx, `INSERT INTO s3_objects (`+objectColumns+`, seq) VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.Name, o.Key, o.VersionID, o.DeleteMarker, o.Size, o.ETag, o.Modified.UnixMilli(), o.Blob, string(meta), string(tags),
		o.StorageClass, o.ChecksumAlg, o.Checksum, o.ChecksumType, o.Parts, seq)
	return oldBlobs, err
}

// deleteVersion removes one version for good, making the newest remaining
// version the latest.
func (s *store) deleteVersion(ctx context.Context, tx *sql.Tx, bucketName, key, versionID string) (blob string, wasMarker bool, err error) {
	var latest bool
	err = tx.QueryRowContext(ctx, `SELECT blob, delete_marker, latest FROM s3_objects WHERE bucket = ? AND key = ? AND version_id = ?`, bucketName, key, versionID).
		Scan(&blob, &wasMarker, &latest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil // deleting a missing version succeeds, as in S3
	}
	if err != nil {
		return "", false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM s3_objects WHERE bucket = ? AND key = ? AND version_id = ?`, bucketName, key, versionID); err != nil {
		return "", false, err
	}
	if latest {
		_, err = tx.ExecContext(ctx, `UPDATE s3_objects SET latest = 1, noncurrent_since = NULL WHERE bucket = ? AND key = ? AND seq = (SELECT MAX(seq) FROM s3_objects WHERE bucket = ? AND key = ?)`,
			bucketName, key, bucketName, key)
	}
	return blob, wasMarker, err
}

func (s *store) config(ctx context.Context, q querier, bucketName, kind string) ([]byte, bool, error) {
	var body []byte
	err := q.QueryRowContext(ctx, `SELECT body FROM s3_configs WHERE bucket = ? AND kind = ?`, bucketName, kind).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return body, err == nil, err
}

func (s *store) setConfig(ctx context.Context, q querier, bucketName, kind string, body []byte) error {
	_, err := q.ExecContext(ctx, `INSERT OR REPLACE INTO s3_configs (bucket, kind, body) VALUES (?, ?, ?)`, bucketName, kind, body)
	return err
}

func (s *store) deleteConfig(ctx context.Context, q querier, bucketName, kind string) error {
	_, err := q.ExecContext(ctx, `DELETE FROM s3_configs WHERE bucket = ? AND kind = ?`, bucketName, kind)
	return err
}

func newVersionID() string {
	u := uuid.New()
	return hex.EncodeToString(u[:])
}

func etagOf(md5sum []byte) string { return fmt.Sprintf("%q", hex.EncodeToString(md5sum)) }
