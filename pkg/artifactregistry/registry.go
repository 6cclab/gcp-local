package artifactregistry

// The Docker Registry HTTP API (the OCI distribution spec), what docker push
// and docker pull speak: uploads, blobs, manifests and tags, for standard
// Docker repositories.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxManifest caps a manifest's size, as registries do.
const maxManifest = 4 << 20

var uploadIDPattern = regexp.MustCompile(`^[0-9a-f-]{36}$`)

// registryError writes an error in the registry's format.
func registryError(w http.ResponseWriter, code int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": kind, "message": message}}})
}

func (s *Service) serveRegistry(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	if r.URL.Path == "/v2" || r.URL.Path == "/v2/" {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
		return
	}
	if r.URL.Path == "/v2/_catalog" {
		registryError(w, http.StatusNotFound, "UNSUPPORTED", "local-stack lists images through the Artifact Registry API, not the catalog.")
		return
	}
	p, ok := parseRegistryPath(r.URL.Path)
	if !ok {
		registryError(w, http.StatusNotFound, "NAME_INVALID", "Use PROJECT_ID/REPOSITORY/IMAGE, as after LOCATION-docker.pkg.dev/ in Google Cloud.")
		return
	}
	n, err := s.dockerRepo(p)
	if err != nil {
		registryError(w, http.StatusNotFound, "NAME_UNKNOWN", status.Convert(err).Message())
		return
	}
	switch p.Kind {
	case "uploads":
		s.serveUpload(w, r, p)
	case "blobs":
		s.serveBlob(w, r, p)
	case "manifests":
		s.serveManifest(w, r, p, n)
	case "tags":
		s.serveTags(w, r, p, n)
	}
}

// dockerRepo finds the standard Docker repository a registry path names. In
// Google Cloud the location is in the host name; locally the repository is
// found by project and ID.
func (s *Service) dockerRepo(p registryPath) (repoName, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(p.Project)
	if err != nil {
		return repoName{}, err
	}
	rows, err := db.Query(`SELECT spec FROM ar_repositories WHERE name LIKE ?`, "projects/"+p.Project+"/locations/%/repositories/"+p.Repo)
	if err != nil {
		return repoName{}, err
	}
	defer rows.Close()
	var found []*artifactregistrypb.Repository
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		repo := &artifactregistrypb.Repository{}
		if err := protojsonUnmarshal(spec, repo); err == nil {
			found = append(found, repo)
		}
	}
	switch len(found) {
	case 0:
		return repoName{}, status.Errorf(codes.NotFound, "Repository %s isn't in project %s: create it first (format DOCKER).", p.Repo, p.Project)
	case 1:
	default:
		return repoName{}, status.Errorf(codes.NotFound, "Project %s has a repository %s in more than one location; local-stack can't tell which one you mean.", p.Project, p.Repo)
	}
	repo := found[0]
	if repo.Format != artifactregistrypb.Repository_DOCKER {
		return repoName{}, status.Errorf(codes.NotFound, "Repository %s is a %s repository, not DOCKER.", p.Repo, repo.Format)
	}
	if repo.Mode != artifactregistrypb.Repository_STANDARD_REPOSITORY {
		return repoName{}, status.Errorf(codes.NotFound, "Repository %s is a %s: local-stack's registry serves standard repositories only.", p.Repo, repo.Mode)
	}
	return parseRepo(repo.Name)
}

// ---- Uploads ----

func (s *Service) uploadURL(p registryPath, id string) string {
	return "/v2/" + p.Project + "/" + p.Repo + "/" + p.Image + "/blobs/uploads/" + id
}

func (s *Service) blobURL(p registryPath, digest string) string {
	return "/v2/" + p.Project + "/" + p.Repo + "/" + p.Image + "/blobs/" + digest
}

func (s *Service) serveUpload(w http.ResponseWriter, r *http.Request, p registryPath) {
	if p.Ref == "" {
		if r.Method != http.MethodPost {
			registryError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "Start an upload with POST.")
			return
		}
		// Mounting a blob from another repository: blobs are kept per
		// project, so one already here needs no upload.
		if d := r.URL.Query().Get("mount"); d != "" && s.hasBlob(p.Project, d) {
			w.Header().Set("Location", s.blobURL(p, d))
			w.Header().Set("Docker-Content-Digest", d)
			w.WriteHeader(http.StatusCreated)
			return
		}
		id := uuid.NewString()
		path := s.uploadPath(p.Project, id)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		f, err := os.Create(path)
		if err != nil {
			registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		f.Close()
		// A monolithic upload: the blob comes with the POST.
		if d := r.URL.Query().Get("digest"); d != "" {
			if err := appendUpload(path, r.Body); err != nil {
				registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
				return
			}
			s.finishUpload(w, p, id, d)
			return
		}
		w.Header().Set("Location", s.uploadURL(p, id))
		w.Header().Set("Docker-Upload-UUID", id)
		w.Header().Set("Range", "0-0")
		w.WriteHeader(http.StatusAccepted)
		return
	}

	if !uploadIDPattern.MatchString(p.Ref) {
		registryError(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "No such upload.")
		return
	}
	path := s.uploadPath(p.Project, p.Ref)
	info, err := os.Stat(path)
	if err != nil {
		registryError(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "No such upload: it finished, was cancelled, or local-stack restarted.")
		return
	}
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Location", s.uploadURL(p, p.Ref))
		w.Header().Set("Docker-Upload-UUID", p.Ref)
		w.Header().Set("Range", uploadRange(info.Size()))
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPatch:
		if cr := r.Header.Get("Content-Range"); cr != "" {
			start, ok := rangeStart(cr)
			if !ok || start != info.Size() {
				w.Header().Set("Range", uploadRange(info.Size()))
				registryError(w, http.StatusRequestedRangeNotSatisfiable, "BLOB_UPLOAD_INVALID", fmt.Sprintf("The chunk starts at %s; the upload has %d bytes.", cr, info.Size()))
				return
			}
		}
		if err := appendUpload(path, r.Body); err != nil {
			registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		info, _ = os.Stat(path)
		w.Header().Set("Location", s.uploadURL(p, p.Ref))
		w.Header().Set("Docker-Upload-UUID", p.Ref)
		w.Header().Set("Range", uploadRange(info.Size()))
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPut:
		if err := appendUpload(path, r.Body); err != nil {
			registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		s.finishUpload(w, p, p.Ref, r.URL.Query().Get("digest"))
	case http.MethodDelete:
		os.Remove(path)
		w.WriteHeader(http.StatusNoContent)
	default:
		registryError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "Uploads take GET, PATCH, PUT and DELETE.")
	}
}

// uploadRange is the Range header for an upload holding size bytes.
func uploadRange(size int64) string {
	if size == 0 {
		return "0-0"
	}
	return "0-" + strconv.FormatInt(size-1, 10)
}

// rangeStart reads where a chunk's Content-Range (START-END) starts.
func rangeStart(cr string) (int64, bool) {
	cr = strings.TrimPrefix(cr, "bytes ")
	start, _, ok := strings.Cut(cr, "-")
	n, err := strconv.ParseInt(start, 10, 64)
	return n, ok && err == nil && n >= 0
}

func appendUpload(path string, body io.Reader) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// fileDigest is a file's sha256 digest and size.
func fileDigest(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), n, nil
}

// finishUpload checks an upload against its digest and keeps it as a blob.
func (s *Service) finishUpload(w http.ResponseWriter, p registryPath, id, want string) {
	path := s.uploadPath(p.Project, id)
	if !digestPattern.MatchString(want) {
		os.Remove(path)
		registryError(w, http.StatusBadRequest, "DIGEST_INVALID", "Finish an upload with ?digest=sha256:... .")
		return
	}
	got, size, err := fileDigest(path)
	if err != nil {
		registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
		return
	}
	if got != want {
		os.Remove(path)
		registryError(w, http.StatusBadRequest, "DIGEST_INVALID", fmt.Sprintf("The upload's digest is %s, not %s.", got, want))
		return
	}
	dst := s.blobPath(p.Project, want)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
		return
	}
	s.mu.Lock()
	err = os.Rename(path, dst)
	if err == nil {
		var db *sql.DB
		if db, err = s.db(p.Project); err == nil {
			_, err = db.Exec(`INSERT INTO ar_blobs (digest, size, created) VALUES (?, ?, ?)
				ON CONFLICT (digest) DO UPDATE SET created = excluded.created`, want, size, s.now().Format(time.RFC3339Nano))
		}
	}
	s.mu.Unlock()
	if err != nil {
		registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
		return
	}
	w.Header().Set("Location", s.blobURL(p, want))
	w.Header().Set("Docker-Content-Digest", want)
	w.WriteHeader(http.StatusCreated)
}

// ---- Blobs ----

func (s *Service) hasBlob(project, digest string) bool {
	if !digestPattern.MatchString(digest) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return false
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM ar_blobs WHERE digest = ?`, digest).Scan(&n)
	return n > 0
}

func (s *Service) serveBlob(w http.ResponseWriter, r *http.Request, p registryPath) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		registryError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "Blobs are deleted with their images, through the Artifact Registry API.")
		return
	}
	if !s.hasBlob(p.Project, p.Ref) {
		registryError(w, http.StatusNotFound, "BLOB_UNKNOWN", "No blob "+p.Ref+".")
		return
	}
	f, err := os.Open(s.blobPath(p.Project, p.Ref))
	if err != nil {
		registryError(w, http.StatusNotFound, "BLOB_UNKNOWN", "No blob "+p.Ref+".")
		return
	}
	defer f.Close()
	w.Header().Set("Docker-Content-Digest", p.Ref)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", `"`+p.Ref+`"`)
	// ServeContent handles HEAD and Range requests.
	http.ServeContent(w, r, "", time.Time{}, f)
}

// ---- Manifests ----

func (s *Service) manifestURL(p registryPath, ref string) string {
	return "/v2/" + p.Project + "/" + p.Repo + "/" + p.Image + "/manifests/" + ref
}

// resolveLocked finds the digest a manifest reference (tag or digest) names.
func resolveLocked(db *sql.DB, n repoName, image, ref string) (string, bool) {
	var digest string
	if digestPattern.MatchString(ref) {
		err := db.QueryRow(`SELECT digest FROM ar_manifests WHERE repo = ? AND image = ? AND digest = ?`, n.String(), image, ref).Scan(&digest)
		return digest, err == nil
	}
	err := db.QueryRow(`SELECT digest FROM ar_tags WHERE repo = ? AND image = ? AND tag = ?`, n.String(), image, ref).Scan(&digest)
	return digest, err == nil
}

func (s *Service) serveManifest(w http.ResponseWriter, r *http.Request, p registryPath, n repoName) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.mu.Lock()
		db, err := s.db(p.Project)
		var mt string
		var content []byte
		digest, ok := "", false
		if err == nil {
			if digest, ok = resolveLocked(db, n, p.Image, p.Ref); ok {
				err = db.QueryRow(`SELECT media_type, content FROM ar_manifests WHERE repo = ? AND image = ? AND digest = ?`, n.String(), p.Image, digest).Scan(&mt, &content)
			}
		}
		s.mu.Unlock()
		if err != nil || !ok {
			registryError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", fmt.Sprintf("No manifest %s for %s.", p.Ref, p.Image))
			return
		}
		w.Header().Set("Content-Type", mt)
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("ETag", `"`+digest+`"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		if r.Method == http.MethodGet {
			w.Write(content)
		}
	case http.MethodPut:
		s.putManifest(w, r, p, n)
	case http.MethodDelete:
		s.mu.Lock()
		defer s.mu.Unlock()
		db, err := s.db(p.Project)
		if err != nil {
			registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		digest, ok := resolveLocked(db, n, p.Image, p.Ref)
		if !ok {
			registryError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", fmt.Sprintf("No manifest %s for %s.", p.Ref, p.Image))
			return
		}
		if digestPattern.MatchString(p.Ref) {
			err = s.deleteManifestLocked(db, n, p.Image, digest)
		} else {
			// Deleting by tag removes the tag only.
			_, err = db.Exec(`DELETE FROM ar_tags WHERE repo = ? AND image = ? AND tag = ?`, n.String(), p.Image, p.Ref)
		}
		if err != nil {
			registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		w.WriteHeader(http.StatusAccepted)
	default:
		registryError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "Manifests take GET, HEAD, PUT and DELETE.")
	}
}

func (s *Service) putManifest(w http.ResponseWriter, r *http.Request, p registryPath, n repoName) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxManifest+1))
	if err != nil {
		registryError(w, http.StatusBadRequest, "MANIFEST_INVALID", err.Error())
		return
	}
	if len(body) > maxManifest {
		registryError(w, http.StatusRequestEntityTooLarge, "SIZE_INVALID", "A manifest can be at most 4 MiB.")
		return
	}
	m, mt, err := parseManifest(body, r.Header.Get("Content-Type"))
	if err != nil {
		var im invalidManifest
		if !errors.As(err, &im) {
			err = errInvalidManifest("it isn't valid JSON")
		}
		registryError(w, http.StatusBadRequest, "MANIFEST_INVALID", "The manifest is invalid: "+err.Error()+".")
		return
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	isDigest := digestPattern.MatchString(p.Ref)
	if isDigest && p.Ref != digest {
		registryError(w, http.StatusBadRequest, "DIGEST_INVALID", fmt.Sprintf("The manifest's digest is %s, not %s.", digest, p.Ref))
		return
	}
	if !isDigest && !tagPattern.MatchString(p.Ref) {
		registryError(w, http.StatusBadRequest, "TAG_INVALID", "Invalid tag "+p.Ref+": use letters, digits, _, . and -, up to 128 characters.")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(p.Project)
	if err != nil {
		registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
		return
	}
	// What a manifest refers to must already be pushed: blobs for an
	// image, manifests of the same image for an index.
	for _, b := range m.blobs() {
		var c int
		db.QueryRow(`SELECT COUNT(*) FROM ar_blobs WHERE digest = ?`, b.Digest).Scan(&c)
		if c == 0 {
			registryError(w, http.StatusBadRequest, "MANIFEST_BLOB_UNKNOWN", "Blob "+b.Digest+" isn't pushed yet.")
			return
		}
	}
	if isIndex(mt) {
		for _, d := range m.Manifests {
			if _, ok := resolveLocked(db, n, p.Image, d.Digest); !ok {
				registryError(w, http.StatusBadRequest, "MANIFEST_UNKNOWN", "Manifest "+d.Digest+" isn't pushed yet.")
				return
			}
		}
	}
	if _, err := db.Exec(`INSERT INTO ar_manifests (repo, image, digest, media_type, content, created) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (repo, image, digest) DO NOTHING`, n.String(), p.Image, digest, mt, body, s.now().Format(time.RFC3339Nano)); err != nil {
		registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
		return
	}
	if !isDigest {
		if err := s.setTagLocked(db, n, p.Image, p.Ref, digest); err != nil {
			registryError(w, http.StatusBadRequest, "TAG_INVALID", status.Convert(err).Message())
			return
		}
	}
	w.Header().Set("Location", s.manifestURL(p, digest))
	w.Header().Set("Docker-Content-Digest", digest)
	w.WriteHeader(http.StatusCreated)
}

// ---- Tags ----

func (s *Service) serveTags(w http.ResponseWriter, r *http.Request, p registryPath, n repoName) {
	s.mu.Lock()
	db, err := s.db(p.Project)
	var tags []string
	if err == nil {
		var rows *sql.Rows
		rows, err = db.Query(`SELECT tag FROM ar_tags WHERE repo = ? AND image = ? ORDER BY tag`, n.String(), p.Image)
		if err == nil {
			for rows.Next() {
				var t string
				rows.Scan(&t)
				tags = append(tags, t)
			}
			rows.Close()
		}
	}
	s.mu.Unlock()
	if err != nil {
		registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
		return
	}
	// Pages, as the spec has them: n tags after last.
	if last := r.URL.Query().Get("last"); last != "" {
		i := sort.SearchStrings(tags, last)
		if i < len(tags) && tags[i] == last {
			i++
		}
		tags = tags[i:]
	}
	if limit, err := strconv.Atoi(r.URL.Query().Get("n")); err == nil && limit >= 0 && limit < len(tags) {
		tags = tags[:limit]
		w.Header().Set("Link", fmt.Sprintf(`</v2/%s/%s/%s/tags/list?n=%d&last=%s>; rel="next"`, p.Project, p.Repo, p.Image, limit, tags[len(tags)-1]))
	}
	if tags == nil {
		tags = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"name": p.Project + "/" + p.Repo + "/" + p.Image, "tags": tags})
}
