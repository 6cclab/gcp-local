package storage

import (
	"bytes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/6cclab/stackyard/pkg/seal"
	"time"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

type objectAttrs struct {
	ContentType        string            `json:"contentType,omitempty"`
	ContentEncoding    string            `json:"contentEncoding,omitempty"`
	ContentDisposition string            `json:"contentDisposition,omitempty"`
	ContentLanguage    string            `json:"contentLanguage,omitempty"`
	CacheControl       string            `json:"cacheControl,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
	// Extra holds fields gcp-local stores without modelling (customTime,
	// eventBasedHold, storageClass, …). See extraFields.
	Extra map[string]json.RawMessage `json:"extra,omitempty"`
}

type objectRecord struct {
	Bucket         string
	Name           string
	Project        string
	Generation     int64
	Metageneration int64
	Live           bool
	Size           int64
	MD5            []byte
	CRC32C         uint32
	objectAttrs
	Created, Updated time.Time
	Deleted          *time.Time
	SoftDeleted      *time.Time // set while the generation sits in soft delete
	HardDelete       *time.Time // when soft delete lets go of it
	EventReleased    *time.Time // when its event-based hold was last released
	RetentionExpires *time.Time // when the bucket's retention policy lets go of it
	ACL              []ACLRule  // loaded by single-object reads, not by listings
}

// objectWrite describes an object to create. It is stored as JSON for
// resumable uploads, so its fields carry JSON tags.
type objectWrite struct {
	Bucket        string      `json:"bucket"`
	Name          string      `json:"name"`
	Attrs         objectAttrs `json:"attrs"`
	Conds         conditions  `json:"conds"`
	PredefinedACL string      `json:"predefinedAcl,omitempty"`
	WantCRC32C    *uint32     `json:"wantCrc32c,omitempty"`
	WantMD5       []byte      `json:"wantMd5,omitempty"`

	// Encryption: a customer-managed Cloud KMS key (kmsKeyName, else the
	// bucket's default) or the hash of a customer-supplied key.
	KMSKeyName        string `json:"kmsKeyName,omitempty"`
	CustomerKeySHA256 string `json:"customerKeySha256,omitempty"`
	// CopySourceKey is the customer-supplied key for a copy's source. Not stored.
	customerKey       *customerKey
	EncryptedStaging  bool         `json:"encryptedStaging,omitempty"`
	SealedCustomerKey []byte       `json:"sealedCustomerKey,omitempty"`
	CopySourceKey     *customerKey `json:"-"`
	// InPlace replaces the live generation without keeping it, soft-deleted
	// or noncurrent: for gcp-local's own writes, like a log sink's hourly
	// file, which is written again for every entry.
	InPlace           bool `json:"-"`
	restoreGeneration int64
	copySourceACL     bool
}

// stagedBlob is object data written to a temp file and hashed, not yet committed.
type stagedBlob struct {
	stagingKey []byte
	encrypted  bool
	path       string
	size       int64
	md5        []byte
	crc32c     uint32
}

func (b *stagedBlob) discard() {
	if b != nil && b.path != "" {
		os.Remove(b.path)
	}
}

func (b *stagedBlob) verify(w objectWrite) error {
	if w.WantCRC32C != nil && *w.WantCRC32C != b.crc32c {
		return badRequest("invalid", fmt.Sprintf("Provided CRC32C %q doesn't match calculated CRC32C %q.",
			encodeCRC32C(*w.WantCRC32C), encodeCRC32C(b.crc32c)))
	}
	if len(w.WantMD5) > 0 && !bytes.Equal(w.WantMD5, b.md5) {
		return badRequest("invalid", fmt.Sprintf("Provided MD5 hash %q doesn't match calculated MD5 hash %q.",
			base64.StdEncoding.EncodeToString(w.WantMD5), base64.StdEncoding.EncodeToString(b.md5)))
	}
	return nil
}

func encodeCRC32C(c uint32) string {
	return base64.StdEncoding.EncodeToString([]byte{byte(c >> 24), byte(c >> 16), byte(c >> 8), byte(c)})
}

func randomID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// stage copies r into a temp file under the bucket's project, hashing as it goes.
// It holds the lock only to find the project, so a slow upload doesn't block others.
func (s *Service) stage(bucket string, r io.Reader) (*stagedBlob, error) {
	s.mu.Lock()
	project, ok := s.buckets[bucket]
	s.mu.Unlock()
	if !ok {
		return nil, bucketNotFound()
	}
	dir := s.stagingDir(project)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "blob-")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	key := make([]byte, 32)
	rand.Read(key)
	b := &stagedBlob{path: f.Name(), stagingKey: key}
	m, c := md5.New(), crc32.New(castagnoli)
	n, err := io.Copy(io.MultiWriter(&cipher.StreamWriter{S: stagingStream(key, 0), W: f}, m, c), r)
	if err == nil {
		err = f.Close()
	}
	if err != nil {
		b.discard()
		return nil, err
	}
	b.size, b.md5, b.crc32c = n, m.Sum(nil), c.Sum32()
	return b, nil
}

// PutObject stores r as a new generation of an object.
func (s *Service) PutObject(w objectWrite, r io.Reader) (*objectRecord, error) {
	if err := validateObjectName(w.Name); err != nil {
		return nil, err
	}
	b, err := s.stage(w.Bucket, r)
	if err != nil {
		return nil, err
	}
	return s.commit(w, b)
}

// commit makes a staged blob the live generation of w.Name. It takes ownership
// of b: on failure the temp file is removed.
func (s *Service) commit(w objectWrite, b *stagedBlob) (*objectRecord, error) {
	committed := false
	defer func() {
		if !committed {
			b.discard()
		}
	}()
	if err := b.verify(w); err != nil {
		return nil, err
	}

	var out []outbound
	defer s.send(&out) // after the unlock below
	s.mu.Lock()
	defer s.mu.Unlock()

	project, db, err := s.bucketDB(w.Bucket)
	if err != nil {
		return nil, err
	}
	rules, err := s.rulesLocked(db, w.Bucket)
	if err != nil {
		return nil, err
	}
	versioning := rules.Versioning
	current, err := s.getObjectLocked(db, w.Bucket, w.Name, 0, false)
	if err != nil && !isNotFound(err) {
		return nil, err
	}
	exists := current != nil
	var curGen, curMeta int64
	if exists {
		curGen, curMeta = current.Generation, current.Metageneration
	}
	if err := w.Conds.check(exists, curGen, curMeta, false); err != nil {
		return nil, err
	}
	now := s.now()
	if exists {
		if err := rules.deleteBlocker(w.Bucket, w.Name, stateOf(current), now, versioning, false); err != nil {
			return nil, err
		}
	}
	attrs, err := s.protectNew(project, rules, w, now)
	if err != nil {
		return nil, err
	}

	var old *objectRecord
	if w.restoreGeneration != 0 {
		old, err = s.softDeletedLocked(db, w.Bucket, w.Name, w.restoreGeneration)
		if err != nil {
			return nil, err
		}
	}
	var acl []ACLRule
	if old != nil && w.copySourceACL {
		acl = old.ACL
	} else if w.PredefinedACL != "" {
		if acl, err = predefinedObjectACL(w.PredefinedACL, projectNumber(project)); err != nil {
			return nil, err
		}
	} else if acl, err = loadACL(db, "default", w.Bucket, "", 0); err != nil {
		return nil, err
	}

	gen := s.nextGeneration()
	nowUS := micros(now)
	dst := s.blobPath(project, w.Bucket, gen)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return nil, err
	}
	if err := s.writeBlob(b, dst, w, &attrs); err != nil {
		return nil, err
	}
	b.discard()
	b.path = dst // discard removes the final path if the transaction fails

	metadata, err := json.Marshal(nonNilMap(attrs.Metadata))
	if err != nil {
		return nil, err
	}
	extra, err := json.Marshal(nonNilRaw(mergeExtra(nil, attrs.Extra)))
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	blobGone := false
	if exists {
		retire, keep := rules, versioning
		if w.InPlace {
			retire.SoftDelete, keep = 0, false
		}
		if blobGone, err = s.retireLocked(tx, w.Bucket, current, retire, keep, now); err != nil {
			return nil, err
		}
	}
	if rules.HNS {
		if err := createParents(tx, w.Bucket, w.Name, nowUS); err != nil {
			return nil, err
		}
	}
	a := attrs
	if _, err := tx.Exec(`INSERT INTO objects (bucket, name, generation, metageneration, live, size, md5, crc32c,
		content_type, content_encoding, content_disposition, content_language, cache_control, metadata, created_at, updated_at, extra)
		VALUES (?, ?, ?, 1, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.Bucket, w.Name, gen, b.size, b.md5, b.crc32c,
		a.ContentType, a.ContentEncoding, a.ContentDisposition, a.ContentLanguage, a.CacheControl, string(metadata), nowUS, nowUS, string(extra)); err != nil {
		return nil, err
	}
	if err := replaceACL(tx, "object", w.Bucket, w.Name, gen, acl); err != nil {
		return nil, err
	}
	if old != nil {
		if err := deleteGeneration(tx, w.Bucket, w.Name, old.Generation); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	if old != nil {
		os.Remove(s.blobPath(project, w.Bucket, old.Generation))
	}
	if blobGone {
		os.Remove(s.blobPath(project, w.Bucket, current.Generation))
	}
	obj, err := s.getObjectLocked(db, w.Bucket, w.Name, gen, true)
	if err != nil {
		return nil, err
	}
	if exists {
		// The replaced generation is archived (versioning) or deleted, then
		// the new one finalized, as Cloud Storage reports an overwrite.
		old, event := current, EventDelete
		if versioning {
			event = EventArchive
			if o, err := s.getObjectLocked(db, w.Bucket, w.Name, current.Generation, false); err == nil {
				old = o
			}
		}
		s.notifyLocked(&out, db, event, old, map[string]string{"overwrittenByGeneration": strconv.FormatInt(gen, 10)})
		s.notifyLocked(&out, db, EventFinalize, obj, map[string]string{"overwroteGeneration": strconv.FormatInt(current.Generation, 10)})
	} else {
		s.notifyLocked(&out, db, EventFinalize, obj, nil)
	}
	return obj, nil
}

// retireLocked takes a generation out of service. With keepNoncurrent
// (versioning, for the live generation) it becomes noncurrent. Otherwise, with
// soft delete on, it is hidden until the bucket's soft delete duration has
// passed; with soft delete off, its row and ACL go. blobGone says the caller
// should remove the blob after the transaction commits.
func (s *Service) retireLocked(tx *sql.Tx, bucket string, o *objectRecord, rules bucketRules, keepNoncurrent bool, now time.Time) (blobGone bool, err error) {
	switch {
	case keepNoncurrent:
		_, err = tx.Exec(`UPDATE objects SET live = 0, deleted_at = ? WHERE bucket = ? AND name = ? AND generation = ?`,
			micros(now), bucket, o.Name, o.Generation)
	case rules.SoftDelete > 0:
		_, err = tx.Exec(`UPDATE objects SET live = 0, deleted_at = ?, soft_deleted_at = ?, hard_delete_at = ? WHERE bucket = ? AND name = ? AND generation = ?`,
			micros(now), micros(now), micros(now.Add(rules.SoftDelete)), bucket, o.Name, o.Generation)
	default:
		return true, deleteGeneration(tx, bucket, o.Name, o.Generation)
	}
	return false, err
}

// protectNew applies the bucket's protection to an object being written: the
// default event-based hold, retention and holds the writer asked for, and
// the key it is encrypted with. It returns the attributes to store.
func (s *Service) protectNew(project string, rules bucketRules, w objectWrite, now time.Time) (objectAttrs, error) {
	a := w.Attrs
	extra := mergeExtra(nil, a.Extra)
	if rules.Autoclass.Enabled {
		extra = mergeExtra(extra, map[string]json.RawMessage{"storageClass": mustJSON("STANDARD"), autoclassAccess: json.RawMessage("null")})
	}
	if _, set := extra["eventBasedHold"]; !set && rules.DefaultEventHold {
		extra = mergeExtra(extra, map[string]json.RawMessage{"eventBasedHold": json.RawMessage("true")})
	}
	next := stateFrom(now, nil, extra)
	if err := rules.checkProtectionChange(nil, next, now, false); err != nil {
		return a, err
	}
	key := w.KMSKeyName
	if key == "" && w.CustomerKeySHA256 == "" {
		key = rules.DefaultKMSKey
	}
	switch {
	case key != "" && w.CustomerKeySHA256 != "":
		return a, badRequest("invalid", "An object can't use both a Cloud KMS key and a customer-supplied key.")
	case key != "":
		if err := checkKeyLocation(rules.Location, key); err != nil {
			return a, err
		}
		version, err := s.checkKey(project, key, true)
		if err != nil {
			return a, err
		}
		extra = mergeExtra(extra, map[string]json.RawMessage{"kmsKeyName": mustJSON(version)})
	case w.CustomerKeySHA256 != "":
		extra = mergeExtra(extra, map[string]json.RawMessage{"customerEncryption": mustJSON(map[string]string{
			"encryptionAlgorithm": "AES256", "keySha256": w.CustomerKeySHA256})})
	}
	a.Extra = extra
	return a, nil
}

func mustJSON(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}

// protectionKeys are the stored fields that belong to one generation's
// protection and encryption: a copy or a restore doesn't carry them over.
var protectionKeys = []string{"temporaryHold", "eventBasedHold", "retention", "kmsKeyName", "customerEncryption", blobEncryption}

func withoutProtection(extra map[string]json.RawMessage) map[string]json.RawMessage {
	patch := map[string]json.RawMessage{}
	for _, k := range protectionKeys {
		if _, ok := extra[k]; ok {
			patch[k] = json.RawMessage("null")
		}
	}
	return mergeExtra(extra, patch)
}

func deleteGeneration(tx *sql.Tx, bucket, name string, generation int64) error {
	if _, err := tx.Exec(`DELETE FROM objects WHERE bucket = ? AND name = ? AND generation = ?`, bucket, name, generation); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM acl WHERE scope = 'object' AND bucket = ? AND object = ? AND generation = ?`, bucket, name, generation)
	return err
}

func isNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == 404
}

const objectColumns = `name, generation, metageneration, live, size, md5, crc32c, content_type, content_encoding,
	content_disposition, content_language, cache_control, metadata, created_at, updated_at, deleted_at, extra,
	soft_deleted_at, hard_delete_at, event_released_at`

func scanObject(row interface{ Scan(...any) error }, bucket string) (*objectRecord, error) {
	o := &objectRecord{Bucket: bucket}
	var metadata, extra string
	var created, updated int64
	var deleted, softDeleted, hardDelete, released sql.NullInt64
	err := row.Scan(&o.Name, &o.Generation, &o.Metageneration, &o.Live, &o.Size, &o.MD5, &o.CRC32C,
		&o.ContentType, &o.ContentEncoding, &o.ContentDisposition, &o.ContentLanguage, &o.CacheControl,
		&metadata, &created, &updated, &deleted, &extra, &softDeleted, &hardDelete, &released)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(extra), &o.Extra); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(metadata), &o.Metadata); err != nil {
		return nil, err
	}
	o.Created, o.Updated = fromMicros(created), fromMicros(updated)
	for dst, v := range map[**time.Time]sql.NullInt64{&o.Deleted: deleted, &o.SoftDeleted: softDeleted, &o.HardDelete: hardDelete, &o.EventReleased: released} {
		if v.Valid {
			t := fromMicros(v.Int64)
			*dst = &t
		}
	}
	return o, nil
}

// withRetention sets when the bucket's retention policy lets go of o.
func (r bucketRules) withRetention(o *objectRecord) *objectRecord {
	if exp, ok := r.retentionExpiry(stateOf(o)); ok {
		o.RetentionExpires = &exp
	}
	return o
}

// getObjectLocked reads one generation (0 = the live one). Callers hold s.mu.
func (s *Service) getObjectLocked(db *sql.DB, bucket, name string, generation int64, withACL bool) (*objectRecord, error) {
	var row *sql.Row
	if generation == 0 {
		row = db.QueryRow(`SELECT `+objectColumns+` FROM objects WHERE bucket = ? AND name = ? AND live = 1`, bucket, name)
	} else {
		row = db.QueryRow(`SELECT `+objectColumns+` FROM objects WHERE bucket = ? AND name = ? AND generation = ? AND soft_deleted_at IS NULL`, bucket, name, generation)
	}
	o, err := scanObject(row, bucket)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, objectNotFound(bucket, name)
	}
	if err != nil {
		return nil, err
	}
	return s.finishObjectLocked(db, o, withACL)
}

// finishObjectLocked adds what a scanned row doesn't carry: its project, the
// bucket's retention expiry and, when asked for, its ACL.
func (s *Service) finishObjectLocked(db *sql.DB, o *objectRecord, withACL bool) (*objectRecord, error) {
	o.Project = s.buckets[o.Bucket]
	rules, err := s.rulesLocked(db, o.Bucket)
	if err != nil {
		return nil, err
	}
	rules.withRetention(o)
	rules.Autoclass.apply(o, s.now())
	if withACL {
		if o.ACL, err = loadACL(db, "object", o.Bucket, o.Name, o.Generation); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// GetSoftDeletedObject returns a soft-deleted generation's metadata.
func (s *Service) GetSoftDeletedObject(bucket, name string, generation int64) (*objectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return nil, err
	}
	return s.softDeletedLocked(db, bucket, name, generation)
}

// softDeletedLocked finds a soft-deleted generation (0 = the latest).
func (s *Service) softDeletedLocked(db *sql.DB, bucket, name string, generation int64) (*objectRecord, error) {
	q := `SELECT ` + objectColumns + ` FROM objects WHERE bucket = ? AND name = ? AND soft_deleted_at IS NOT NULL`
	args := []any{bucket, name}
	if generation != 0 {
		q += ` AND generation = ?`
		args = append(args, generation)
	}
	o, err := scanObject(db.QueryRow(q+` ORDER BY generation DESC LIMIT 1`, args...), bucket)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, objectNotFound(bucket, name)
	}
	if err != nil {
		return nil, err
	}
	return s.finishObjectLocked(db, o, true)
}

// RestoreObject makes a soft-deleted generation (0 = the latest) the live
// object again, as a new generation with the same data, as GCS does. The
// preconditions apply to the live object it replaces. It doesn't bring back
// the generation's holds, retention or ACL, unless copySourceACL.
func (s *Service) RestoreObject(bucket, name string, generation int64, conds conditions, copySourceACL bool) (*objectRecord, error) {
	s.mu.Lock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	old, err := s.softDeletedLocked(db, bucket, name, generation)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	f, err := os.Open(s.blobPath(old.Project, bucket, old.Generation))
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := s.stage(bucket, f)
	if err != nil {
		return nil, err
	}
	w := objectWrite{Bucket: bucket, Name: name, Conds: conds, Attrs: old.objectAttrs, WantCRC32C: &old.CRC32C, WantMD5: old.MD5,
		CustomerKeySHA256: storedCustomerKeyHash(old.Extra), restoreGeneration: old.Generation, copySourceACL: copySourceACL}
	w.Attrs.Extra = withoutProtection(old.Extra)
	if encrypted := old.Extra[blobEncryption]; encrypted != nil {
		b.encrypted = true
		b.size, b.md5, b.crc32c = old.Size, old.MD5, old.CRC32C
		w.Attrs.Extra[blobEncryption] = encrypted
	}
	json.Unmarshal(old.Extra["kmsKeyName"], &w.KMSKeyName)
	return s.commit(w, b)
}

// GetObject returns an object's metadata (generation 0 = the live one).
func (s *Service) GetObject(bucket, name string, generation int64, conds conditions) (*objectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return nil, err
	}
	o, err := s.getObjectLocked(db, bucket, name, generation, true)
	if err != nil {
		return nil, err
	}
	return o, conds.check(true, o.Generation, o.Metageneration, true)
}

// OpenObject returns an object's metadata and an open handle on its data. The
// file stays readable even if the generation is deleted while it's being served.
func (s *Service) OpenObject(bucket, name string, generation int64, conds conditions, keys ...*customerKey) (*objectRecord, readSeekCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return nil, nil, err
	}
	o, err := s.getObjectLocked(db, bucket, name, generation, false)
	if err != nil {
		return nil, nil, err
	}
	if err := conds.check(true, o.Generation, o.Metageneration, true); err != nil {
		return nil, nil, err
	}
	var supplied *customerKey
	if len(keys) > 0 {
		supplied = keys[0]
	}
	f, err := s.openBlobLocked(o, supplied)
	if err != nil {
		return nil, nil, err
	}
	if err := s.recordAccess(db, o); err != nil {
		f.Close()
		return nil, nil, err
	}
	return o, f, nil
}

// ListObjects returns a bucket's objects whose names start with prefix, sorted by
// name then generation. versions includes noncurrent generations.
func (s *Service) ListObjects(bucket, prefix string, versions bool) ([]*objectRecord, error) {
	if versions {
		return s.queryObjects(bucket, prefix, ` AND soft_deleted_at IS NULL`)
	}
	return s.queryObjects(bucket, prefix, ` AND live = 1`)
}

// ListSoftDeleted returns a bucket's soft-deleted generations, sorted like ListObjects.
func (s *Service) ListSoftDeleted(bucket, prefix string) ([]*objectRecord, error) {
	return s.queryObjects(bucket, prefix, ` AND soft_deleted_at IS NOT NULL`)
}

func (s *Service) queryObjects(bucket, prefix, where string) ([]*objectRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return nil, err
	}
	rules, err := s.rulesLocked(db, bucket)
	if err != nil {
		return nil, err
	}
	q := `SELECT ` + objectColumns + ` FROM objects WHERE bucket = ? AND substr(name, 1, ?) = ?` + where
	q += ` ORDER BY name, generation`
	rows, err := db.Query(q, bucket, len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*objectRecord
	for rows.Next() {
		o, err := scanObject(rows, bucket)
		if err != nil {
			return nil, err
		}
		rules.Autoclass.apply(o, s.now())
		out = append(out, rules.withRetention(o))
	}
	return out, rows.Err()
}

// objectPatch holds the fields an object patch sets; nil means unchanged.
type objectPatch struct {
	ContentType        *string
	ContentEncoding    *string
	ContentDisposition *string
	ContentLanguage    *string
	CacheControl       *string
	Metadata           map[string]*string         // a nil value deletes the key
	ClearMetadata      bool                       // "metadata": null
	ACL                []ACLRule                  // replaces the ACL when non-nil
	Extra              map[string]json.RawMessage // unmodelled fields; null deletes
}

func (p objectPatch) apply(a objectAttrs) objectAttrs {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = *v
		}
	}
	set(&a.ContentType, p.ContentType)
	set(&a.ContentEncoding, p.ContentEncoding)
	set(&a.ContentDisposition, p.ContentDisposition)
	set(&a.ContentLanguage, p.ContentLanguage)
	set(&a.CacheControl, p.CacheControl)
	if p.ClearMetadata {
		a.Metadata = nil
	}
	a.Metadata = applyStringPatch(a.Metadata, p.Metadata)
	a.Extra = mergeExtra(a.Extra, p.Extra)
	return a
}

// PatchObject updates an object generation's metadata and bumps its metageneration.
func (s *Service) PatchObject(bucket, name string, generation int64, p objectPatch, conds conditions) (*objectRecord, error) {
	for _, r := range p.ACL {
		if err := validateRole(r.Role, false); err != nil {
			return nil, err
		}
	}
	var out []outbound
	defer s.send(&out) // after the unlock below
	s.mu.Lock()
	defer s.mu.Unlock()
	_, db, err := s.bucketDB(bucket)
	if err != nil {
		return nil, err
	}
	o, err := s.getObjectLocked(db, bucket, name, generation, false)
	if err != nil {
		return nil, err
	}
	if err := conds.check(true, o.Generation, o.Metageneration, false); err != nil {
		return nil, err
	}
	a := p.apply(o.objectAttrs)
	rules, err := s.rulesLocked(db, bucket)
	if err != nil {
		return nil, err
	}
	prev := stateOf(o)
	next := stateFrom(o.Created, nil, a.Extra)
	now := s.now()
	if err := rules.checkProtectionChange(&prev, next, now, conds.OverrideUnlockedRetention); err != nil {
		return nil, err
	}
	// Releasing an event-based hold starts the retention clock.
	released := o.EventReleased
	if prev.EventHold && !next.EventHold {
		released = &now
	}
	var releasedUS any
	if released != nil {
		releasedUS = micros(*released)
	}
	metadata, err := json.Marshal(nonNilMap(a.Metadata))
	if err != nil {
		return nil, err
	}
	extra, err := json.Marshal(nonNilRaw(a.Extra))
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE objects SET content_type = ?, content_encoding = ?, content_disposition = ?, content_language = ?,
		cache_control = ?, metadata = ?, extra = ?, event_released_at = ?, metageneration = metageneration + 1, updated_at = ?
		WHERE bucket = ? AND name = ? AND generation = ?`,
		a.ContentType, a.ContentEncoding, a.ContentDisposition, a.ContentLanguage, a.CacheControl, string(metadata),
		string(extra), releasedUS, micros(now), bucket, name, o.Generation); err != nil {
		return nil, err
	}
	if p.ACL != nil {
		if err := replaceACL(tx, "object", bucket, name, o.Generation, p.ACL); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	updated, err := s.getObjectLocked(db, bucket, name, o.Generation, true)
	if err == nil {
		s.notifyLocked(&out, db, EventMetadataUpdate, updated, nil)
	}
	return updated, err
}

// DeleteObject deletes the live object (generation 0) or one specific generation.
// Deleting the live object in a versioned bucket keeps it as a noncurrent version;
// deleting a specific generation removes it for good.
func (s *Service) DeleteObject(bucket, name string, generation int64, conds conditions) error {
	var out []outbound
	defer s.send(&out) // after the unlock below
	s.mu.Lock()
	defer s.mu.Unlock()
	project, db, err := s.bucketDB(bucket)
	if err != nil {
		return err
	}
	o, err := s.getObjectLocked(db, bucket, name, generation, false)
	if err != nil {
		return err
	}
	if err := conds.check(true, o.Generation, o.Metageneration, false); err != nil {
		return err
	}
	rules, err := s.rulesLocked(db, bucket)
	if err != nil {
		return err
	}
	keep := generation == 0 && rules.Versioning
	now := s.now()
	if err := rules.deleteBlocker(bucket, name, stateOf(o), now, keep, false); err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	blobGone, err := s.retireLocked(tx, bucket, o, rules, keep, now)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if blobGone {
		os.Remove(s.blobPath(project, bucket, o.Generation))
	}
	if keep {
		if archived, err := s.getObjectLocked(db, bucket, name, o.Generation, false); err == nil {
			s.notifyLocked(&out, db, EventArchive, archived, nil)
		}
	} else {
		s.notifyLocked(&out, db, EventDelete, o, nil)
	}
	return nil
}

// CopyObject copies a source generation to a new destination object. The
// destination starts with the source's metadata, then the patch applies.
// dst.KMSKeyName and dst.CustomerKeySHA256 say how the copy is encrypted.
func (s *Service) CopyObject(srcBucket, srcName string, srcGen int64, srcConds conditions, dst objectWrite, patch objectPatch) (*objectRecord, error) {
	if err := validateObjectName(dst.Name); err != nil {
		return nil, err
	}
	src, f, err := s.OpenObject(srcBucket, srcName, srcGen, srcConds, dst.CopySourceKey)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := s.stage(dst.Bucket, f)
	if err != nil {
		return nil, err
	}
	// The copy starts with the source's metadata, not its holds, retention or keys.
	attrs := src.objectAttrs
	attrs.Extra = withoutProtection(attrs.Extra)
	dst.Attrs = patch.apply(attrs)
	return s.commit(dst, b)
}

// ---- ACL operations ----

// aclTarget names an ACL: a bucket's ("bucket"), a bucket's default object ACL
// ("default"), or an object generation's ("object"; generation 0 = live).
type aclTarget struct {
	Scope      string
	Bucket     string
	Object     string
	Generation int64
}

// resolveLocked checks the target exists and pins an object target to a concrete generation.
func (s *Service) resolveACLLocked(t aclTarget) (*sql.DB, aclTarget, error) {
	_, db, err := s.bucketDB(t.Bucket)
	if err != nil {
		return nil, t, err
	}
	if t.Scope == "object" {
		o, err := s.getObjectLocked(db, t.Bucket, t.Object, t.Generation, false)
		if err != nil {
			return nil, t, err
		}
		t.Generation = o.Generation
	}
	return db, t, nil
}

// ListACL returns an ACL and the generation it belongs to (object ACLs only).
func (s *Service) ListACL(t aclTarget) ([]ACLRule, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, t, err := s.resolveACLLocked(t)
	if err != nil {
		return nil, 0, err
	}
	rules, err := loadACL(db, t.Scope, t.Bucket, t.Object, t.Generation)
	return rules, t.Generation, err
}

// GetACL returns one entry of an ACL.
func (s *Service) GetACL(t aclTarget, entity string) (ACLRule, int64, error) {
	rules, gen, err := s.ListACL(t)
	if err != nil {
		return ACLRule{}, 0, err
	}
	for _, r := range rules {
		if r.Entity == entity {
			return r, gen, nil
		}
	}
	return ACLRule{}, 0, notFound(fmt.Sprintf("No ACL entry for entity %q.", entity))
}

// SetACL adds or replaces one entry of an ACL. Changing a bucket's or object's
// ACL bumps its metageneration, as in GCS.
func (s *Service) SetACL(t aclTarget, rule ACLRule) (ACLRule, int64, error) {
	if rule.Entity == "" {
		return ACLRule{}, 0, badRequest("required", "Required field: entity.")
	}
	if err := validateRole(rule.Role, t.Scope == "bucket"); err != nil {
		return ACLRule{}, 0, err
	}
	var out []outbound
	defer s.send(&out)
	s.mu.Lock()
	defer s.mu.Unlock()
	db, t, err := s.resolveACLLocked(t)
	if err != nil {
		return ACLRule{}, 0, err
	}
	tx, err := db.Begin()
	if err != nil {
		return ACLRule{}, 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO acl (scope, bucket, object, generation, entity, role) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (scope, bucket, object, generation, entity) DO UPDATE SET role = excluded.role`,
		t.Scope, t.Bucket, t.Object, t.Generation, rule.Entity, rule.Role); err != nil {
		return ACLRule{}, 0, err
	}
	if err := s.bumpMetagenerationLocked(tx, t); err != nil {
		return ACLRule{}, 0, err
	}
	if err := tx.Commit(); err != nil {
		return ACLRule{}, 0, err
	}
	s.notifyACLChange(&out, db, t)
	return rule, t.Generation, nil
}

// DeleteACL removes one entry of an ACL.
func (s *Service) DeleteACL(t aclTarget, entity string) error {
	var out []outbound
	defer s.send(&out)
	s.mu.Lock()
	defer s.mu.Unlock()
	db, t, err := s.resolveACLLocked(t)
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM acl WHERE scope = ? AND bucket = ? AND object = ? AND generation = ? AND entity = ?`,
		t.Scope, t.Bucket, t.Object, t.Generation, entity)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return notFound(fmt.Sprintf("No ACL entry for entity %q.", entity))
	}
	if err := s.bumpMetagenerationLocked(tx, t); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notifyACLChange(&out, db, t)
	return nil
}

func (s *Service) notifyACLChange(out *[]outbound, db *sql.DB, t aclTarget) {
	if t.Scope == "object" {
		if o, err := s.getObjectLocked(db, t.Bucket, t.Object, t.Generation, true); err == nil {
			s.notifyLocked(out, db, EventMetadataUpdate, o, nil)
		}
	}
}

func (s *Service) bumpMetagenerationLocked(tx *sql.Tx, t aclTarget) error {
	now := micros(s.now())
	if t.Scope == "object" {
		_, err := tx.Exec(`UPDATE objects SET metageneration = metageneration + 1, updated_at = ? WHERE bucket = ? AND name = ? AND generation = ?`,
			now, t.Bucket, t.Object, t.Generation)
		return err
	}
	_, err := tx.Exec(`UPDATE buckets SET metageneration = metageneration + 1, updated_at = ? WHERE name = ?`, now, t.Bucket)
	return err
}

// ---- Resumable uploads ----

// StartUpload opens a resumable upload session. Preconditions are checked when the
// upload completes, against the object as it is then.
func (s *Service) StartUpload(w objectWrite) (string, error) {
	if err := validateObjectName(w.Name); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := randomID()
	if w.customerKey != nil {
		sessionSeal, err := seal.FromFile(filepath.Join(s.stateDir, "storage-upload.key"))
		if err != nil {
			return "", err
		}
		w.SealedCustomerKey = sessionSeal.Seal(w.customerKey.Raw, id)
	}
	w.EncryptedStaging = true
	if _, err := s.uploadStagingKey(id); err != nil {
		return "", err
	}
	spec, err := json.Marshal(w)
	if err != nil {
		return "", err
	}
	project, db, err := s.bucketDB(w.Bucket)
	if err != nil {
		return "", err
	}
	path := s.uploadPath(project, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		return "", err
	}
	if _, err := db.Exec(`INSERT INTO uploads (id, bucket, spec, received, created_at) VALUES (?, ?, ?, 0, ?)`,
		id, w.Bucket, string(spec), micros(s.now())); err != nil {
		os.Remove(path)
		return "", err
	}
	return id, nil
}

type uploadSession struct {
	id         string
	project    string
	write      objectWrite
	received   int64
	stagingKey []byte
}

func (s *Service) loadUpload(id string) (*uploadSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for project, db := range s.dbs {
		var spec string
		var received int64
		err := db.QueryRow(`SELECT spec, received FROM uploads WHERE id = ?`, id).Scan(&spec, &received)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		u := &uploadSession{id: id, project: project, received: received}
		if err := json.Unmarshal([]byte(spec), &u.write); err != nil {
			return nil, err
		}
		if len(u.write.SealedCustomerKey) != 0 {
			sessionSeal, err := seal.FromFile(filepath.Join(s.stateDir, "storage-upload.key"))
			if err != nil {
				return nil, err
			}
			raw, err := sessionSeal.Open(u.write.SealedCustomerKey, id)
			if err != nil {
				return nil, err
			}
			u.write.customerKey = &customerKey{Raw: raw, SHA256: u.write.CustomerKeySHA256}
		}
		if u.write.EncryptedStaging {
			u.stagingKey, err = s.uploadStagingKey(id)
			if err != nil {
				return nil, err
			}
		}
		return u, nil
	}
	return nil, notFound("No such upload session.")
}

func (s *Service) setUploadReceived(u *uploadSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(u.project)
	if err != nil {
		return err
	}
	_, err = db.Exec(`UPDATE uploads SET received = ? WHERE id = ?`, u.received, u.id)
	return err
}

func (s *Service) endUpload(u *uploadSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if db, err := s.db(u.project); err == nil {
		db.Exec(`DELETE FROM uploads WHERE id = ?`, u.id)
	}
	os.Remove(s.uploadPath(u.project, u.id))
}

// uploadProgress is the outcome of one resumable-upload request: either the
// committed object, or how many bytes have been received so far.
type uploadProgress struct {
	Object   *objectRecord
	Received int64
}

// UploadChunk handles one request to a resumable session: appends the chunk (if
// any) and commits the object once all bytes are in. finalCRC is the CRC32C the
// client sent with the final chunk, if any.
func (s *Service) UploadChunk(id string, rng uploadRange, body io.Reader, finalCRC *uint32) (uploadProgress, error) {
	lock, _ := s.uploadLocks.LoadOrStore(id, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	u, err := s.loadUpload(id)
	if err != nil {
		return uploadProgress{}, err
	}
	if rng.HasData {
		if err := s.appendChunk(u, rng, body); err != nil {
			return uploadProgress{}, err
		}
	}
	if rng.ToEnd && rng.Total < 0 {
		rng.Total = u.received // the body ended, and so did the object
	}
	if rng.Total >= 0 && u.received > rng.Total {
		return uploadProgress{}, badRequest("invalid", fmt.Sprintf("Upload has %d bytes, more than the declared total of %d.", u.received, rng.Total))
	}
	if rng.Total < 0 || u.received < rng.Total {
		if err := s.setUploadReceived(u); err != nil {
			return uploadProgress{}, err
		}
		return uploadProgress{Received: u.received}, nil
	}

	b, err := hashFile(s.uploadPath(u.project, u.id), u.stagingKey)
	if err != nil {
		return uploadProgress{}, err
	}
	w := u.write
	if finalCRC != nil {
		w.WantCRC32C = finalCRC
	}
	// Commit publishes the generation and consumes the session file.
	obj, err := s.commit(w, b)
	s.endUpload(u)
	s.uploadLocks.Delete(id)
	if err != nil {
		return uploadProgress{}, err
	}
	return uploadProgress{Object: obj, Received: obj.Size}, nil
}

// appendChunk writes a chunk to the session file. A chunk overlapping bytes already
// received (a client retry) has the overlap skipped; a gap is an error.
func (s *Service) appendChunk(u *uploadSession, rng uploadRange, body io.Reader) error {
	if rng.First > u.received {
		return badRequest("invalid", fmt.Sprintf("Chunk starts at byte %d, but the upload has only received %d bytes.", rng.First, u.received))
	}
	want := rng.Last - rng.First + 1
	if rng.ToEnd {
		want = math.MaxInt64
	}
	if skip := u.received - rng.First; skip > 0 {
		n, err := io.CopyN(io.Discard, body, min(skip, want))
		if err != nil {
			return badRequest("invalid", fmt.Sprintf("Chunk body is shorter than its Content-Range: %v.", err))
		}
		want -= n
	}
	f, err := os.OpenFile(s.uploadPath(u.project, u.id), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	// Discard any uncommitted bytes left after a process interruption.
	if err := f.Truncate(u.received); err != nil {
		return err
	}
	var target io.Writer = f
	if len(u.stagingKey) > 0 {
		target = &cipher.StreamWriter{S: stagingStream(u.stagingKey, u.received), W: f}
	}
	n, err := io.Copy(target, io.LimitReader(body, want))
	if rng.ToEnd {
		if err != nil {
			f.Truncate(u.received)
			return err
		}
		u.received += n
		return nil
	}
	if err == nil && n != want {
		err = badRequest("invalid", fmt.Sprintf("Chunk body is shorter than its Content-Range: got %d bytes, expected %d.", n, want))
	}
	if err == nil {
		if extra, _ := io.CopyN(io.Discard, body, 1); extra > 0 {
			err = badRequest("invalid", "Chunk body is longer than its Content-Range.")
		}
	}
	if err != nil {
		f.Truncate(u.received)
		return err
	}
	u.received += n
	return nil
}

func hashFile(path string, key []byte) (*stagedBlob, error) {
	b := &stagedBlob{path: path, stagingKey: key}
	f, err := b.open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m, c := md5.New(), crc32.New(castagnoli)
	n, err := io.Copy(io.MultiWriter(m, c), f)
	if err != nil {
		return nil, err
	}
	b.size, b.md5, b.crc32c = n, m.Sum(nil), c.Sum32()
	return b, nil
}

// CancelUpload ends a resumable session and drops the bytes received so far.
func (s *Service) CancelUpload(id string) error {
	lock, _ := s.uploadLocks.LoadOrStore(id, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	u, err := s.loadUpload(id)
	if err != nil {
		return err
	}
	s.endUpload(u)
	s.uploadLocks.Delete(id)
	return nil
}
