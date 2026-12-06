package registry

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Schema retains the existing Artifact Registry table names for state compatibility.
const Schema = `
CREATE TABLE ar_manifests (
 repo TEXT NOT NULL,
 image TEXT NOT NULL,
 digest TEXT NOT NULL,
 media_type TEXT NOT NULL,
 content BLOB NOT NULL,
 created TEXT NOT NULL,
 PRIMARY KEY (repo, image, digest)
);
CREATE TABLE ar_tags (
 repo TEXT NOT NULL,
 image TEXT NOT NULL,
 tag TEXT NOT NULL,
 digest TEXT NOT NULL,
 PRIMARY KEY (repo, image, tag)
);
CREATE TABLE ar_blobs (
 digest TEXT PRIMARY KEY,
 size INTEGER NOT NULL,
 created TEXT NOT NULL
);
`

const MaxManifest = 4 << 20

type Error struct {
	Status        int
	Code, Message string
}

func (e *Error) Error() string { return e.Message }

func invalid(code, message string) error { return &Error{http.StatusBadRequest, code, message} }

// Files stores upload sessions and content-addressed blobs within one database partition.
// Callers serialize operations that use the same storage.
type Files struct {
	Dir       string
	UploadKey string
	BlobKey   string
}

func BlobPath(dir, digest string) string {
	return filepath.Join(dir, "blobs", strings.Replace(digest, ":", "-", 1))
}

var uploadIDPattern = regexp.MustCompile(`^[0-9a-f-]{36}$`)

func ValidUploadID(id string) bool { return uploadIDPattern.MatchString(id) }

func (f Files) uploadPath(id string) string {
	return filepath.Join(f.Dir, "uploads", f.UploadKey, id)
}

func (f Files) Start() (string, error) {
	id := uuid.NewString()
	path := f.uploadPath(id)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	return id, file.Close()
}

func (f Files) Append(id string, offset int64, body io.Reader) (int64, error) {
	if !ValidUploadID(id) {
		return 0, os.ErrNotExist
	}
	path := f.uploadPath(id)
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if info.Size() != offset {
		return info.Size(), invalid("BLOB_UPLOAD_INVALID", "The upload offset does not match.")
	}
	if err := appendUpload(path, body); err != nil {
		return offset, errors.Join(err, os.Truncate(path, offset))
	}
	info, err = os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (f Files) Complete(db *sql.DB, id, want string, now time.Time) (int64, error) {
	if !ValidUploadID(id) {
		return 0, os.ErrNotExist
	}
	path := f.uploadPath(id)
	if !DigestPattern.MatchString(want) {
		os.Remove(path)
		return 0, invalid("DIGEST_INVALID", "Finish an upload with ?digest=sha256:... .")
	}
	got, size, err := fileDigest(path)
	if err != nil {
		return 0, err
	}
	if got != want {
		os.Remove(path)
		return 0, invalid("DIGEST_INVALID", fmt.Sprintf("The upload's digest is %s, not %s.", got, want))
	}
	dst := f.BlobPath(want)
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return 0, err
	}
	linkErr := os.Link(path, dst)
	if linkErr != nil && !errors.Is(linkErr, os.ErrExist) {
		return 0, linkErr
	}
	_, err = db.Exec(`INSERT INTO ar_blobs (digest, size, created) VALUES (?, ?, ?)
  ON CONFLICT(digest) DO UPDATE SET created = excluded.created`, f.blobID(want), size, now.Format(time.RFC3339Nano))
	if err != nil {
		if linkErr == nil {
			err = errors.Join(err, os.Remove(dst))
		}
		return 0, err
	}
	return size, os.Remove(path)
}

func (f Files) blobID(digest string) string {
	if f.BlobKey == "" {
		return digest
	}
	return f.BlobKey + "/" + digest
}

func (f Files) BlobPath(digest string) string {
	if f.BlobKey == "" {
		return BlobPath(f.Dir, digest)
	}
	return BlobPath(filepath.Join(f.Dir, "repositories", f.BlobKey), digest)
}

func (f Files) BlobSize(db *sql.DB, digest string) (int64, error) {
	if !DigestPattern.MatchString(digest) {
		return 0, sql.ErrNoRows
	}
	var size int64
	err := db.QueryRow(`SELECT size FROM ar_blobs WHERE digest = ?`, f.blobID(digest)).Scan(&size)
	return size, err
}

func (f Files) HasBlob(db *sql.DB, digest string) bool {
	_, err := f.BlobSize(db, digest)
	return err == nil
}

type StoredManifest struct {
	Digest, MediaType string
	Content           []byte
	Created           time.Time
}

func ManifestDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func GetManifest(db *sql.DB, repo Repository, ref string) (StoredManifest, error) {
	digest := ref
	if !DigestPattern.MatchString(ref) {
		err := db.QueryRow(`SELECT digest FROM ar_tags WHERE repo = ? AND image = ? AND tag = ?`, repo.Key, repo.Image, ref).Scan(&digest)
		if err != nil {
			return StoredManifest{}, err
		}
	}
	out := StoredManifest{Digest: digest}
	var created string
	err := db.QueryRow(`SELECT media_type, content, created FROM ar_manifests WHERE repo = ? AND image = ? AND digest = ?`,
		repo.Key, repo.Image, digest).Scan(&out.MediaType, &out.Content, &created)
	if err == nil {
		out.Created, err = time.Parse(time.RFC3339Nano, created)
	}
	return out, err
}

func PutManifest(db *sql.DB, repo Repository, ref string, body []byte, contentType string, now time.Time,
	checkTag func(*sql.DB, Repository, string, string) error) (StoredManifest, error) {
	if len(body) > MaxManifest {
		return StoredManifest{}, &Error{http.StatusRequestEntityTooLarge, "SIZE_INVALID", "A manifest can be at most 4 MiB."}
	}
	manifest, mediaType, err := ParseManifest(body, contentType)
	if err != nil {
		var invalidJSON invalidManifest
		if !errors.As(err, &invalidJSON) {
			err = errInvalidManifest("it isn't valid JSON")
		}
		return StoredManifest{}, invalid("MANIFEST_INVALID", "The manifest is invalid: "+err.Error()+".")
	}
	digest := ManifestDigest(body)
	isDigest := DigestPattern.MatchString(ref)
	if isDigest && ref != digest {
		return StoredManifest{}, invalid("DIGEST_INVALID", fmt.Sprintf("The manifest's digest is %s, not %s.", digest, ref))
	}
	if !isDigest && !TagPattern.MatchString(ref) {
		return StoredManifest{}, invalid("TAG_INVALID", "Invalid tag "+ref+": use letters, digits, _, . and -, up to 128 characters.")
	}
	for _, blob := range manifest.Blobs() {
		if !(Files{BlobKey: repo.BlobKey}).HasBlob(db, blob.Digest) {
			return StoredManifest{}, invalid("MANIFEST_BLOB_UNKNOWN", "Blob "+blob.Digest+" isn't pushed yet.")
		}
	}
	if IsIndex(mediaType) {
		for _, entry := range manifest.Manifests {
			if _, err := GetManifest(db, repo, entry.Digest); err != nil {
				return StoredManifest{}, invalid("MANIFEST_UNKNOWN", "Manifest "+entry.Digest+" isn't pushed yet.")
			}
		}
	}
	if !isDigest && checkTag != nil {
		if err := checkTag(db, repo, ref, digest); err != nil {
			return StoredManifest{}, err
		}
	}
	return storeManifest(db, repo, ref, body, mediaType, digest, now)
}

// CacheManifest records a pull-through manifest before its dependencies are fetched.
func CacheManifest(db *sql.DB, repo Repository, ref string, body []byte, contentType string, now time.Time) (StoredManifest, error) {
	if len(body) > MaxManifest {
		return StoredManifest{}, invalid("SIZE_INVALID", "A manifest can be at most 4 MiB.")
	}
	_, mediaType, err := ParseManifest(body, contentType)
	if err != nil {
		return StoredManifest{}, err
	}
	digest := ManifestDigest(body)
	if ref != digest && (DigestPattern.MatchString(ref) || !TagPattern.MatchString(ref)) {
		return StoredManifest{}, invalid("DIGEST_INVALID", "The upstream manifest does not match the requested reference.")
	}
	return storeManifest(db, repo, ref, body, mediaType, digest, now)
}

func storeManifest(db *sql.DB, repo Repository, ref string, body []byte, mediaType, digest string, now time.Time) (StoredManifest, error) {
	isDigest := DigestPattern.MatchString(ref)
	tx, err := db.Begin()
	if err != nil {
		return StoredManifest{}, err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO ar_manifests (repo, image, digest, media_type, content, created) VALUES (?, ?, ?, ?, ?, ?)
  ON CONFLICT (repo, image, digest) DO NOTHING`, repo.Key, repo.Image, digest, mediaType, body, now.Format(time.RFC3339Nano))
	if err != nil {
		return StoredManifest{}, err
	}
	if !isDigest {
		if err := SetTag(tx, repo, ref, digest); err != nil {
			return StoredManifest{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return StoredManifest{}, err
	}
	return GetManifest(db, repo, digest)
}

func SetTag(db interface {
	Exec(string, ...any) (sql.Result, error)
}, repo Repository, tag, digest string) error {
	_, err := db.Exec(`INSERT INTO ar_tags (repo, image, tag, digest) VALUES (?, ?, ?, ?)
  ON CONFLICT (repo, image, tag) DO UPDATE SET digest = excluded.digest`, repo.Key, repo.Image, tag, digest)
	return err
}

func Tags(db *sql.DB, repo Repository, digest string) ([]string, error) {
	rows, err := db.Query(`SELECT tag FROM ar_tags WHERE repo = ? AND image = ? AND (? = '' OR digest = ?) ORDER BY tag`,
		repo.Key, repo.Image, digest, digest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []string{}
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}
