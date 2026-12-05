package registry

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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var InvalidName = errors.New("invalid registry name")

// Repository identifies the database partition and image where registry data lives.
type Repository struct {
	Scope, Key, Image string
	// UploadKey optionally isolates upload sessions by repository.
	UploadKey string
	BlobKey   string
}

// Handler serves Distribution requests using cloud-specific repository lookup and policy.
type Handler struct {
	Lock                                                    sync.Locker
	DB                                                      func(string) (*sql.DB, error)
	Now                                                     func() time.Time
	BlobDir                                                 func(string) string
	Resolve                                                 func(Path, *http.Request) (Repository, error)
	CheckTag                                                func(*sql.DB, Repository, string, string) error
	DeleteManifest                                          func(*sql.DB, Repository, string) error
	ErrorMessage                                            func(error) string
	InvalidName, CatalogError, BlobDeleteError, RestartName string
}

func (s *Handler) files(repo Repository) Files {
	return Files{Dir: s.BlobDir(repo.Scope), UploadKey: repo.UploadKey, BlobKey: repo.BlobKey}
}

func registryError(w http.ResponseWriter, code int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": kind, "message": message}}})
}

func (s *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	switch r.URL.Path {
	case "/v2", "/v2/":
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
		return
	case "/v2/_catalog":
		registryError(w, http.StatusNotFound, "UNSUPPORTED", s.CatalogError)
		return
	}
	p, ok := ParsePath(r.URL.Path)
	if !ok {
		registryError(w, http.StatusNotFound, "NAME_INVALID", s.InvalidName)
		return
	}
	s.Lock.Lock()
	defer s.Lock.Unlock()
	repo, err := s.Resolve(p, r)
	if errors.Is(err, InvalidName) {
		registryError(w, http.StatusNotFound, "NAME_INVALID", s.InvalidName)
		return
	}
	if err != nil {
		msg := err.Error()
		if s.ErrorMessage != nil {
			msg = s.ErrorMessage(err)
		}
		registryError(w, http.StatusNotFound, "NAME_UNKNOWN", msg)
		return
	}
	db, err := s.DB(repo.Scope)
	if err != nil {
		registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
		return
	}
	switch p.Kind {
	case "uploads":
		s.serveUpload(w, r, p, repo, db)
	case "blobs":
		s.serveBlob(w, r, p, repo, db)
	case "manifests":
		s.serveManifest(w, r, p, repo, db)
	case "tags":
		s.serveTags(w, r, p, repo, db)
	}
}

func (s *Handler) uploadURL(p Path, id string) string {
	return "/v2/" + p.Name + "/blobs/uploads/" + id
}

func (s *Handler) blobURL(p Path, digest string) string {
	return "/v2/" + p.Name + "/blobs/" + digest
}

func (s *Handler) serveUpload(w http.ResponseWriter, r *http.Request, p Path, repo Repository, db *sql.DB) {
	if p.Ref == "" {
		if r.Method != http.MethodPost {
			registryError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "Start an upload with POST.")
			return
		}
		// Mounting a blob from another repository: blobs are kept per
		// project, so one already here needs no upload.
		if d := r.URL.Query().Get("mount"); d != "" && s.files(repo).HasBlob(db, d) {
			w.Header().Set("Location", s.blobURL(p, d))
			w.Header().Set("Docker-Content-Digest", d)
			w.WriteHeader(http.StatusCreated)
			return
		}
		id, err := s.files(repo).Start()
		if err != nil {
			registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		// A monolithic upload: the blob comes with the POST.
		if d := r.URL.Query().Get("digest"); d != "" {
			if _, err := s.files(repo).Append(id, 0, r.Body); err != nil {
				registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
				return
			}
			s.finishUpload(w, p, repo, db, id, d)
			return
		}
		w.Header().Set("Location", s.uploadURL(p, id))
		w.Header().Set("Docker-Upload-UUID", id)
		w.Header().Set("Range", "0-0")
		w.WriteHeader(http.StatusAccepted)
		return
	}

	if !ValidUploadID(p.Ref) {
		registryError(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "No such upload.")
		return
	}
	path := s.files(repo).uploadPath(p.Ref)
	info, err := os.Stat(path)
	if err != nil {
		registryError(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "No such upload: it finished, was cancelled, or "+s.RestartName+" restarted.")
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
		size, err := s.files(repo).Append(p.Ref, info.Size(), r.Body)
		if err != nil {
			registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		w.Header().Set("Location", s.uploadURL(p, p.Ref))
		w.Header().Set("Docker-Upload-UUID", p.Ref)
		w.Header().Set("Range", uploadRange(size))
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPut:
		if _, err := s.files(repo).Append(p.Ref, info.Size(), r.Body); err != nil {
			registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			return
		}
		s.finishUpload(w, p, repo, db, p.Ref, r.URL.Query().Get("digest"))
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

func (s *Handler) finishUpload(w http.ResponseWriter, p Path, repo Repository, db *sql.DB, id, digest string) {
	if _, err := s.files(repo).Complete(db, id, digest, s.Now()); err != nil {
		var failure *Error
		if errors.As(err, &failure) {
			registryError(w, failure.Status, failure.Code, failure.Message)
		} else {
			registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
		}
		return
	}
	w.Header().Set("Location", s.blobURL(p, digest))
	w.Header().Set("Docker-Content-Digest", digest)
	w.WriteHeader(http.StatusCreated)
}

func (s *Handler) serveBlob(w http.ResponseWriter, r *http.Request, p Path, repo Repository, db *sql.DB) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		registryError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", s.BlobDeleteError)
		return
	}
	if !s.files(repo).HasBlob(db, p.Ref) {
		registryError(w, http.StatusNotFound, "BLOB_UNKNOWN", "No blob "+p.Ref+".")
		return
	}
	f, err := os.Open(s.files(repo).BlobPath(p.Ref))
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

func (s *Handler) serveManifest(w http.ResponseWriter, r *http.Request, p Path, repo Repository, db *sql.DB) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodDelete:
		image, err := GetManifest(db, repo, p.Ref)
		if err != nil {
			registryError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", fmt.Sprintf("No manifest %s for %s.", p.Ref, repo.Image))
			return
		}
		if r.Method == http.MethodDelete {
			if DigestPattern.MatchString(p.Ref) {
				err = s.DeleteManifest(db, repo, image.Digest)
			} else {
				_, err = db.Exec(`DELETE FROM ar_tags WHERE repo = ? AND image = ? AND tag = ?`, repo.Key, repo.Image, p.Ref)
			}
			if err != nil {
				var failure *Error
				if errors.As(err, &failure) {
					registryError(w, failure.Status, failure.Code, failure.Message)
				} else {
					registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
				}
				return
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", image.MediaType)
		w.Header().Set("Docker-Content-Digest", image.Digest)
		w.Header().Set("ETag", `"`+image.Digest+`"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(image.Content)))
		if r.Method == http.MethodGet {
			w.Write(image.Content)
		}
	case http.MethodPut:
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxManifest+1))
		if err != nil {
			registryError(w, http.StatusBadRequest, "MANIFEST_INVALID", err.Error())
			return
		}
		image, err := PutManifest(db, repo, p.Ref, body, r.Header.Get("Content-Type"), s.Now(), s.CheckTag)
		if err != nil {
			var failure *Error
			if errors.As(err, &failure) {
				registryError(w, failure.Status, failure.Code, failure.Message)
			} else {
				registryError(w, http.StatusInternalServerError, "UNKNOWN", err.Error())
			}
			return
		}
		w.Header().Set("Location", "/v2/"+p.Name+"/manifests/"+image.Digest)
		w.Header().Set("Docker-Content-Digest", image.Digest)
		w.WriteHeader(http.StatusCreated)
	default:
		registryError(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "Manifests take GET, HEAD, PUT and DELETE.")
	}
}

func (s *Handler) serveTags(w http.ResponseWriter, r *http.Request, p Path, repo Repository, db *sql.DB) {
	tags, err := Tags(db, repo, "")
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
	if limit, err := strconv.Atoi(r.URL.Query().Get("n")); err == nil && limit > 0 && limit < len(tags) {
		tags = tags[:limit]
		w.Header().Set("Link", fmt.Sprintf(`</v2/%s/tags/list?n=%d&last=%s>; rel="next"`, p.Name, limit, tags[len(tags)-1]))
	}
	if tags == nil {
		tags = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"name": p.Name, "tags": tags})
}
