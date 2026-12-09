// Package storage emulates the Cloud Storage JSON API, plus the XML-API object
// paths the Go client reads through and signed URLs point at.
package storage

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/kms"
	"github.com/6cclab/stackyard/pkg/local"
)

const serviceName = "storage"

// migrations is the storage schema. Append new steps; never edit old ones.
// Timestamps are Unix microseconds.
var migrations = []string{`
CREATE TABLE buckets (
	name              TEXT PRIMARY KEY,
	location          TEXT NOT NULL,
	storage_class     TEXT NOT NULL,
	versioning        INTEGER NOT NULL DEFAULT 0,
	labels            TEXT NOT NULL DEFAULT '{}',
	iam_configuration TEXT NOT NULL DEFAULT '',
	metageneration    INTEGER NOT NULL,
	created_at        INTEGER NOT NULL,
	updated_at        INTEGER NOT NULL
);
CREATE TABLE objects (
	bucket              TEXT NOT NULL,
	name                TEXT NOT NULL,
	generation          INTEGER NOT NULL,
	metageneration      INTEGER NOT NULL,
	live                INTEGER NOT NULL,
	size                INTEGER NOT NULL,
	md5                 BLOB NOT NULL,
	crc32c              INTEGER NOT NULL,
	content_type        TEXT NOT NULL DEFAULT '',
	content_encoding    TEXT NOT NULL DEFAULT '',
	content_disposition TEXT NOT NULL DEFAULT '',
	content_language    TEXT NOT NULL DEFAULT '',
	cache_control       TEXT NOT NULL DEFAULT '',
	metadata            TEXT NOT NULL DEFAULT '{}',
	created_at          INTEGER NOT NULL,
	updated_at          INTEGER NOT NULL,
	deleted_at          INTEGER,
	PRIMARY KEY (bucket, name, generation)
);
CREATE INDEX objects_live ON objects (bucket, live, name);
-- scope: 'bucket' (bucket ACL), 'default' (default object ACL), 'object'.
CREATE TABLE acl (
	scope      TEXT NOT NULL,
	bucket     TEXT NOT NULL,
	object     TEXT NOT NULL DEFAULT '',
	generation INTEGER NOT NULL DEFAULT 0,
	entity     TEXT NOT NULL,
	role       TEXT NOT NULL,
	PRIMARY KEY (scope, bucket, object, generation, entity)
);
CREATE TABLE uploads (
	id         TEXT PRIMARY KEY,
	bucket     TEXT NOT NULL,
	spec       TEXT NOT NULL,
	received   INTEGER NOT NULL,
	created_at INTEGER NOT NULL
);
`, `
-- Fields gcp-local stores as sent without modelling them (see extraFields).
ALTER TABLE buckets ADD COLUMN extra TEXT NOT NULL DEFAULT '{}';
ALTER TABLE objects ADD COLUMN extra TEXT NOT NULL DEFAULT '{}';
`, `
-- Pub/Sub notification configs; spec is the config as JSON.
CREATE TABLE notifications (
	bucket TEXT NOT NULL,
	id     INTEGER NOT NULL,
	spec   TEXT NOT NULL,
	PRIMARY KEY (bucket, id)
);
`, `
-- Soft delete: a deleted generation stays, hidden, until hard_delete_at.
-- event_released_at is when an event-based hold was last released, where a
-- bucket retention policy's clock restarts.
ALTER TABLE objects ADD COLUMN soft_deleted_at INTEGER;
ALTER TABLE objects ADD COLUMN hard_delete_at INTEGER;
ALTER TABLE objects ADD COLUMN event_released_at INTEGER;
CREATE INDEX objects_soft ON objects (hard_delete_at) WHERE soft_deleted_at IS NOT NULL;
`, `
ALTER TABLE buckets ADD COLUMN generation INTEGER NOT NULL DEFAULT 0;
UPDATE buckets SET generation=created_at;
ALTER TABLE buckets ADD COLUMN original_name TEXT;
ALTER TABLE buckets ADD COLUMN soft_deleted_at INTEGER;
ALTER TABLE buckets ADD COLUMN hard_delete_at INTEGER;
CREATE TABLE bulk_restore_operations (bucket TEXT NOT NULL, id TEXT PRIMARY KEY, spec TEXT NOT NULL);
CREATE TABLE folders (bucket TEXT NOT NULL, name TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, metageneration INTEGER NOT NULL DEFAULT 1, PRIMARY KEY(bucket,name));
CREATE TABLE anywhere_caches (bucket TEXT NOT NULL, id TEXT NOT NULL, spec BLOB NOT NULL, PRIMARY KEY(bucket,id));
CREATE TABLE inventory_configs (name TEXT PRIMARY KEY, spec TEXT NOT NULL, next_at INTEGER NOT NULL);
`}

// Service is the Cloud Storage emulator's state: one SQLite database per project
// for metadata, and blob files under each project's storage directory.
//
// One mutex guards metadata. Blob files are written before the lock is taken and
// never modified once committed, so reads stream them without holding it.
type Service struct {
	stateDir string
	now      func() time.Time

	tickMu  sync.Mutex
	mu      sync.Mutex
	dbs     map[string]*sql.DB // project → database
	buckets map[string]string  // bucket → project (bucket names are global)
	lastGen int64

	uploadLocks sync.Map // upload id → *sync.Mutex

	publisher  Publisher // nil until SetNotifier; guarded by mu
	notifyBase string
	keys       Keys // nil until SetKeys; guarded by mu
	// publishAllowed reports whether a member may publish to a topic; nil
	// (IAM not enforced) allows every one. Set before serving.
	publishAllowed func(member, topic string) bool
}

// Keys is the part of Cloud KMS that Cloud Storage uses for customer-managed
// encryption keys; *kms.Service implements it. Without one, key names are
// recorded as sent.
type Keys interface {
	CheckKey(name, member string) (version string, err error)
}

// SetKeys makes Cloud KMS the place customer-managed keys must exist.
func (s *Service) SetKeys(k Keys) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = k
}

// storageAgent is the service agent that encrypts a project's objects with
// customer-managed keys. It must be allowed to use the key.
func storageAgent(project string) string {
	return "serviceAccount:service-" + projectNumber(project) + "@gs-project-accounts.iam.gserviceaccount.com"
}

// checkKey checks a customer-managed key can encrypt (write) or decrypt
// (read) and returns the key version that applies. Callers hold s.mu.
func (s *Service) checkKey(project, name string, write bool) (string, error) {
	if s.keys == nil {
		return name, nil
	}
	member := ""
	if write {
		member = storageAgent(project)
	}
	version, err := s.keys.CheckKey(name, member)
	switch {
	case err == nil:
		return version, nil
	case errors.Is(err, kms.ErrKeyNotFound):
		return "", badRequest("invalid", fmt.Sprintf("The Cloud KMS key %s doesn't exist. Create it in Cloud KMS first.", name))
	case errors.Is(err, kms.ErrKeyDenied):
		return "", forbidden(fmt.Sprintf("Permission denied on Cloud KMS key. Please ensure that your Cloud Storage service account has been authorized to use this key: grant %s the role %s on it.",
			strings.TrimPrefix(storageAgent(project), "serviceAccount:"), kms.EncrypterRole))
	case errors.Is(err, kms.ErrKeyDisabled):
		return "", &apiError{Code: http.StatusBadRequest, Reason: "cloudKmsDisabledKey", Message: "Cloud KMS key is disabled, destroyed, or scheduled to be destroyed.", XMLCode: "CloudKmsDisabledKey"}
	}
	return "", err
}

// Open loads every project's storage state under stateDir. now is the clock for
// timestamps, generations and signed-URL expiry; nil means time.Now.
func Open(stateDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	s := &Service{
		stateDir: stateDir,
		now:      now,
		dbs:      map[string]*sql.DB{},
		buckets:  map[string]string{},
	}
	projects, err := gcplocal.ListProjects(stateDir)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		db, err := s.db(p)
		if err != nil {
			s.Close()
			return nil, err
		}
		if err := s.loadIndex(p, db); err != nil {
			s.Close()
			return nil, fmt.Errorf("load %s: %w", p, err)
		}
	}
	return s, nil
}

func (s *Service) loadIndex(project string, db *sql.DB) error {
	rows, err := db.Query(`SELECT name FROM buckets WHERE soft_deleted_at IS NULL`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		s.buckets[name] = project
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var maxGen int64
	if err := db.QueryRow(`SELECT MAX(COALESCE((SELECT MAX(generation) FROM objects),0), COALESCE((SELECT MAX(generation) FROM buckets),0))`).Scan(&maxGen); err != nil {
		return err
	}
	if maxGen > s.lastGen {
		s.lastGen = maxGen
	}
	return nil
}

// Close closes every project database.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, db := range s.dbs {
		errs = append(errs, db.Close())
	}
	s.dbs = map[string]*sql.DB{}
	return errors.Join(errs...)
}

// db returns a project's database, opening and migrating it on first use.
// Callers hold s.mu, except Open.
func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, serviceName, migrations); err != nil {
		db.Close()
		return nil, err
	}
	if err := iampolicy.Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	s.dbs[project] = db
	return db, nil
}

// bucketDB returns the project and database holding a bucket. Callers hold s.mu.
func (s *Service) bucketDB(bucket string) (string, *sql.DB, error) {
	project, ok := s.buckets[bucket]
	if !ok {
		return "", nil, bucketNotFound()
	}
	db, err := s.db(project)
	if err != nil {
		return "", nil, err
	}
	if err := s.purgeLocked(project, db, bucket); err != nil {
		return "", nil, err
	}
	return project, db, nil
}

// purgeLocked deletes the soft-deleted generations whose time has come.
func (s *Service) purgeLocked(project string, db *sql.DB, bucket string) error {
	now := micros(s.now())
	rows, err := db.Query(`SELECT name, generation FROM objects WHERE bucket = ? AND soft_deleted_at IS NOT NULL AND hard_delete_at <= ?`, bucket, now)
	if err != nil {
		return err
	}
	type gen struct {
		name string
		n    int64
	}
	var expired []gen
	for rows.Next() {
		var g gen
		if err := rows.Scan(&g.name, &g.n); err != nil {
			rows.Close()
			return err
		}
		expired = append(expired, g)
	}
	rows.Close()
	for _, g := range expired {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if err := deleteGeneration(tx, bucket, g.name, g.n); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		os.Remove(s.blobPath(project, bucket, g.n))
	}
	return nil
}

// rulesLocked reads a bucket's data-protection rules.
func (s *Service) rulesLocked(db *sql.DB, bucket string) (bucketRules, error) {
	var versioning bool
	var extra, location string
	if err := db.QueryRow(`SELECT versioning, extra, location FROM buckets WHERE name = ?`, bucket).Scan(&versioning, &extra, &location); err != nil {
		return bucketRules{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(extra), &fields); err != nil {
		return bucketRules{}, err
	}
	rules := rulesOf(versioning, fields)
	rules.Location = location
	return rules, nil
}

func (s *Service) storageDir(project string) string {
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, project), "storage")
}

func (s *Service) bucketDir(project, bucket string) string {
	return filepath.Join(s.storageDir(project), bucket)
}

func (s *Service) blobPath(project, bucket string, generation int64) string {
	return filepath.Join(s.bucketDir(project, bucket), strconv.FormatInt(generation, 10))
}

// Bucket and object names can't start with ".", so these never collide with a bucket dir.
func (s *Service) stagingDir(project string) string {
	return filepath.Join(s.storageDir(project), ".staging")
}

func (s *Service) uploadPath(project, id string) string {
	return filepath.Join(s.storageDir(project), ".uploads", id)
}

// nextGeneration returns a generation number: the current time in microseconds,
// as GCS does, bumped when needed so generations only ever increase. Callers hold s.mu.
func (s *Service) nextGeneration() int64 {
	g := s.now().UnixMicro()
	if g <= s.lastGen {
		g = s.lastGen + 1
	}
	s.lastGen = g
	return g
}

func micros(t time.Time) int64 { return t.UnixMicro() }

func fromMicros(us int64) time.Time { return time.UnixMicro(us).UTC() }

// ---- Buckets ----

type bucketRecord struct {
	Generation              int64
	SoftDeleted, HardDelete sql.NullInt64
	Name                    string
	Project                 string
	Location                string
	StorageClass            string
	Versioning              bool
	Labels                  map[string]string
	IAMConfiguration        json.RawMessage
	Metageneration          int64
	Created, Updated        time.Time
	ACL                     []ACLRule
	DefaultObjectACL        []ACLRule
	Extra                   map[string]json.RawMessage
}

type bucketInsert struct {
	Name                       string
	Location                   string
	StorageClass               string
	Versioning                 bool
	Labels                     map[string]string
	IAMConfiguration           json.RawMessage
	PredefinedACL              string
	PredefinedDefaultObjectACL string
	Extra                      map[string]json.RawMessage
}

// InsertBucket creates a bucket in a project.
func (s *Service) InsertBucket(project string, in bucketInsert) (*bucketRecord, error) {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return nil, badRequest("invalid", fmt.Sprintf("Invalid project: %q.", project))
	}
	if err := validateBucketName(in.Name); err != nil {
		return nil, err
	}
	num := projectNumber(project)
	acl, err := predefinedBucketACL(in.PredefinedACL, num)
	if err != nil {
		return nil, err
	}
	defACL, err := predefinedObjectACL(in.PredefinedDefaultObjectACL, num)
	if err != nil {
		return nil, err
	}
	if in.Location == "" {
		in.Location = "US"
	}
	if in.StorageClass == "" {
		in.StorageClass = "STANDARD"
	}
	labels, err := json.Marshal(nonNilMap(in.Labels))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	fields, err := bucketProtection(nil, mergeExtra(nil, in.Extra), s.now())
	if err != nil {
		return nil, err
	}
	if key := rulesOf(false, fields).DefaultKMSKey; key != "" {
		if err := checkKeyLocation(in.Location, key); err != nil {
			return nil, err
		}
		if _, err := s.checkKey(project, key, true); err != nil {
			return nil, err
		}
	}
	if err := validateHNS(nil, fields, in.IAMConfiguration); err != nil {
		return nil, err
	}
	if err := normalizeAutoclass(nil, fields, s.now()); err != nil {
		return nil, err
	}
	extra, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}

	if owner, taken := s.buckets[in.Name]; taken {
		if owner == project {
			return nil, conflict("Your previous request to create the named bucket succeeded and you already own it.")
		}
		return nil, conflict("The requested bucket name is not available. The bucket namespace is shared by all users of the system. Please select a different name and try again.")
	}
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	if err := s.purgeExpiredBucketsLocked(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.bucketDir(project, in.Name), 0o755); err != nil {
		return nil, err
	}

	now := micros(s.now())
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO buckets (name, location, storage_class, versioning, labels, iam_configuration, metageneration, created_at, updated_at, extra, generation)
		VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`,
		in.Name, strings.ToUpper(in.Location), in.StorageClass, in.Versioning, string(labels), string(in.IAMConfiguration), now, now, string(extra), s.nextGeneration()); err != nil {
		return nil, err
	}
	if err := replaceACL(tx, "bucket", in.Name, "", 0, acl); err != nil {
		return nil, err
	}
	if err := replaceACL(tx, "default", in.Name, "", 0, defACL); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.buckets[in.Name] = project
	return s.getBucketLocked(in.Name)
}

// GetBucket returns a bucket with its ACLs.
func (s *Service) GetBucket(name string, conds conditions) (*bucketRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.getBucketLocked(name)
	if err != nil {
		return nil, err
	}
	return b, conds.check(true, 0, b.Metageneration, true)
}

func (s *Service) getBucketLocked(name string) (*bucketRecord, error) {
	project, db, err := s.bucketDB(name)
	if err != nil {
		return nil, err
	}
	return readBucket(db, project, name)
}

func readBucket(db *sql.DB, project, name string) (*bucketRecord, error) {
	b := &bucketRecord{Name: name, Project: project}
	var original sql.NullString
	var labels, iam, extra string
	var created, updated int64
	err := db.QueryRow(`SELECT location, storage_class, versioning, labels, iam_configuration, metageneration, created_at, updated_at, extra, generation, soft_deleted_at, hard_delete_at, original_name
		FROM buckets WHERE name = ?`, name).
		Scan(&b.Location, &b.StorageClass, &b.Versioning, &labels, &iam, &b.Metageneration, &created, &updated, &extra, &b.Generation, &b.SoftDeleted, &b.HardDelete, &original)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, bucketNotFound()
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(labels), &b.Labels); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(extra), &b.Extra); err != nil {
		return nil, err
	}
	if iam != "" {
		b.IAMConfiguration = json.RawMessage(iam)
	}
	b.Created, b.Updated = fromMicros(created), fromMicros(updated)
	if original.Valid {
		b.Name = original.String
	}
	if b.ACL, err = loadACL(db, "bucket", name, "", 0); err != nil {
		return nil, err
	}
	if b.DefaultObjectACL, err = loadACL(db, "default", name, "", 0); err != nil {
		return nil, err
	}
	return b, nil
}

// ListBuckets returns a project's buckets sorted by name, without ACLs.
func (s *Service) ListBuckets(project string) ([]*bucketRecord, error) {
	if err := gcplocal.ValidateProjectID(project); err != nil {
		return nil, badRequest("invalid", fmt.Sprintf("Invalid project: %q.", project))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*bucketRecord
	for name, p := range s.buckets {
		if p != project {
			continue
		}
		b, err := s.getBucketLocked(name)
		if err != nil {
			return nil, err
		}
		b.ACL, b.DefaultObjectACL = nil, nil
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// bucketPatch holds the fields a bucket patch sets; nil means unchanged.
type bucketPatch struct {
	Versioning       *bool
	StorageClass     *string
	Labels           map[string]*string // a nil value deletes the label
	ClearLabels      bool               // "labels": null
	IAMConfiguration json.RawMessage
	ACL              []ACLRule                  // replaces the bucket ACL when non-nil
	DefaultObjectACL []ACLRule                  // replaces the default object ACL when non-nil
	Extra            map[string]json.RawMessage // unmodelled fields; null deletes
}

// PatchBucket updates a bucket's mutable fields and bumps its metageneration.
func (s *Service) PatchBucket(name string, p bucketPatch, conds conditions) (*bucketRecord, error) {
	for _, r := range p.ACL {
		if err := validateRole(r.Role, true); err != nil {
			return nil, err
		}
	}
	for _, r := range p.DefaultObjectACL {
		if err := validateRole(r.Role, false); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.getBucketLocked(name)
	if err != nil {
		return nil, err
	}
	if err := conds.check(true, 0, b.Metageneration, false); err != nil {
		return nil, err
	}
	if p.Versioning != nil {
		b.Versioning = *p.Versioning
	}
	if p.StorageClass != nil {
		b.StorageClass = *p.StorageClass
	}
	if p.ClearLabels {
		b.Labels = map[string]string{}
	}
	b.Labels = applyStringPatch(b.Labels, p.Labels)
	if p.IAMConfiguration != nil {
		b.IAMConfiguration = p.IAMConfiguration
	}
	labels, err := json.Marshal(nonNilMap(b.Labels))
	if err != nil {
		return nil, err
	}
	fields, err := bucketProtection(b.Extra, nonNilRaw(mergeExtra(b.Extra, p.Extra)), s.now())
	if err != nil {
		return nil, err
	}
	if key := rulesOf(false, fields).DefaultKMSKey; key != "" && key != rulesOf(false, b.Extra).DefaultKMSKey {
		if err := checkKeyLocation(b.Location, key); err != nil {
			return nil, err
		}
		if _, err := s.checkKey(b.Project, key, true); err != nil {
			return nil, err
		}
	}
	if err := validateHNS(b.Extra, fields, b.IAMConfiguration); err != nil {
		return nil, err
	}
	if err := normalizeAutoclass(b.Extra, fields, s.now()); err != nil {
		return nil, err
	}
	extra, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	_, db, err := s.bucketDB(name)
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE buckets SET versioning = ?, storage_class = ?, labels = ?, iam_configuration = ?, extra = ?,
		metageneration = metageneration + 1, updated_at = ? WHERE name = ?`,
		b.Versioning, b.StorageClass, string(labels), string(b.IAMConfiguration), string(extra), micros(s.now()), name); err != nil {
		return nil, err
	}
	if p.ACL != nil {
		if err := replaceACL(tx, "bucket", name, "", 0, p.ACL); err != nil {
			return nil, err
		}
	}
	if p.DefaultObjectACL != nil {
		if err := replaceACL(tx, "default", name, "", 0, p.DefaultObjectACL); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.getBucketLocked(name)
}

// LockRetentionPolicy makes a bucket's retention policy permanent: it can be
// extended afterwards, never reduced or removed. ifMetagenerationMatch is
// required, as in GCS. Locking a locked policy changes nothing.
func (s *Service) LockRetentionPolicy(name string, ifMetagenerationMatch *int64) (*bucketRecord, error) {
	if ifMetagenerationMatch == nil {
		return nil, badRequest("required", "Required parameter: ifMetagenerationMatch")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.getBucketLocked(name)
	if err != nil {
		return nil, err
	}
	if err := (conditions{IfMetagenerationMatch: ifMetagenerationMatch}).check(true, 0, b.Metageneration, false); err != nil {
		return nil, err
	}
	rules := rulesOf(b.Versioning, b.Extra)
	if rules.RetentionPeriod == 0 {
		return nil, badRequest("invalid", "The bucket has no retention policy to lock.")
	}
	if rules.RetentionLocked {
		return b, nil
	}
	var policy map[string]any
	if err := json.Unmarshal(b.Extra["retentionPolicy"], &policy); err != nil {
		return nil, err
	}
	policy["isLocked"] = true
	b.Extra["retentionPolicy"], _ = json.Marshal(policy)
	extra, err := json.Marshal(b.Extra)
	if err != nil {
		return nil, err
	}
	_, db, err := s.bucketDB(name)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`UPDATE buckets SET extra = ?, metageneration = metageneration + 1, updated_at = ? WHERE name = ?`,
		string(extra), micros(s.now()), name); err != nil {
		return nil, err
	}
	return s.getBucketLocked(name)
}

// DeleteBucket deletes an empty bucket. Noncurrent versions count as content, as in GCS;
// soft-deleted objects don't, and go with the bucket.
func (s *Service) DeleteBucket(name string, conds conditions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.getBucketLocked(name)
	if err != nil {
		return err
	}
	if err := conds.check(true, 0, b.Metageneration, false); err != nil {
		return err
	}
	_, db, err := s.bucketDB(name)
	if err != nil {
		return err
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM objects WHERE bucket = ? AND soft_deleted_at IS NULL`, name).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return conflict("The bucket you tried to delete is not empty.")
	}
	if retention := rulesOf(b.Versioning, b.Extra).SoftDelete; retention > 0 {
		if err := softDeleteBucket(db, name, b.Generation, s.now(), retention); err != nil {
			return err
		}
		delete(s.buckets, name)
		// Keep generation files for recovery. An empty directory can be recreated on write.
		if entries, err := os.ReadDir(s.bucketDir(b.Project, name)); err == nil && len(entries) == 0 {
			return os.Remove(s.bucketDir(b.Project, name))
		}
		return nil
	}
	return s.hardDeleteBucketLocked(db, b.Project, name, name)
}

func (s *Service) hardDeleteBucketLocked(db *sql.DB, project, name, original string) error {
	generations, err := bucketBlobGenerations(db, name)
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM buckets WHERE name = ?`, `DELETE FROM objects WHERE bucket = ?`, `DELETE FROM acl WHERE bucket = ?`, `DELETE FROM uploads WHERE bucket = ?`, `DELETE FROM notifications WHERE bucket = ?`, `DELETE FROM folders WHERE bucket = ?`, `DELETE FROM anywhere_caches WHERE bucket = ?`, `DELETE FROM bulk_restore_operations WHERE bucket = ?`} {
		if _, err := tx.Exec(q, name); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM iam_policies WHERE resource = ?`, bucketPolicyName(name)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	delete(s.buckets, name)
	var errs []error
	for _, gen := range generations {
		if err := os.Remove(s.blobPath(project, original, gen)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	dir := s.bucketDir(project, original)
	if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 && s.buckets[original] == "" {
		errs = append(errs, os.Remove(dir))
	}
	return errors.Join(errs...)
}

// ---- ACL storage ----

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

type queryer interface {
	QueryRow(string, ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
}

func replaceACL(tx execer, scope, bucket, object string, generation int64, rules []ACLRule) error {
	if _, err := tx.Exec(`DELETE FROM acl WHERE scope = ? AND bucket = ? AND object = ? AND generation = ?`,
		scope, bucket, object, generation); err != nil {
		return err
	}
	for _, r := range rules {
		if _, err := tx.Exec(`INSERT INTO acl (scope, bucket, object, generation, entity, role) VALUES (?, ?, ?, ?, ?, ?)`,
			scope, bucket, object, generation, r.Entity, r.Role); err != nil {
			return err
		}
	}
	return nil
}

func loadACL(db queryer, scope, bucket, object string, generation int64) ([]ACLRule, error) {
	rows, err := db.Query(`SELECT entity, role FROM acl WHERE scope = ? AND bucket = ? AND object = ? AND generation = ? ORDER BY entity`,
		scope, bucket, object, generation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	rules := []ACLRule{}
	for rows.Next() {
		var r ACLRule
		if err := rows.Scan(&r.Entity, &r.Role); err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	return rules, rows.Err()
}

func nonNilRaw(m map[string]json.RawMessage) map[string]json.RawMessage {
	if m == nil {
		return map[string]json.RawMessage{}
	}
	return m
}

func nonNilMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// applyStringPatch sets or (for nil values) deletes keys of m.
func applyStringPatch(m map[string]string, patch map[string]*string) map[string]string {
	if len(patch) == 0 {
		return m
	}
	out := make(map[string]string, len(m)+len(patch))
	for k, v := range m {
		out[k] = v
	}
	for k, v := range patch {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = *v
		}
	}
	return out
}
