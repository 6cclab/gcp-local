package artifactregistry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"

	"github.com/6cclab/stackyard/pkg/registry"
)

func (s *Service) serveDockerPull(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == "/v2" || r.URL.Path == "/v2/" {
		return !s.allowed(w, r, "", "")
	}
	p, ok := registry.ParsePath(r.URL.Path)
	if !ok {
		return false
	}
	target, ok := parseRegistryName(p)
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, n, err := s.findRepo(target.Project, target.Repo)
	if err != nil || repo.Format != artifactregistrypb.Repository_DOCKER {
		return false
	}
	a := &artReq{s: s, w: w, r: r, db: db, repo: repo, n: n}
	permission := downloadPermission
	switch {
	case r.Method == http.MethodDelete && p.Kind != "uploads":
		permission = deletePermission
	case p.Kind == "uploads" || !a.read():
		permission = uploadPermission
	}
	if !s.allowed(w, r, permission, n.String()) {
		return true
	}
	if repo.Mode == artifactregistrypb.Repository_STANDARD_REPOSITORY {
		return false
	}

	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	if a.read() && p.Kind != "uploads" {
		for _, leaf := range a.leaves() {
			if leaf.dockerRead(p, target.Image) {
				return true
			}
		}
	}
	code, kind := http.StatusNotFound, "MANIFEST_UNKNOWN"
	if p.Kind == "blobs" {
		kind = "BLOB_UNKNOWN"
	}
	if !a.read() || p.Kind == "uploads" {
		code, kind = http.StatusMethodNotAllowed, "UNSUPPORTED"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": kind, "message": http.StatusText(code)}}})
	return true
}

func (a *artReq) dockerRead(p registry.Path, image string) bool {
	repo := registry.Repository{Key: a.repo.Name, Scope: a.n.Project, Image: image}
	switch p.Kind {
	case "manifests":
		manifest, err := registry.GetManifest(a.db, repo, p.Ref)
		if err != nil && a.remote() {
			body, ctype := a.dockerFetch(image, p, registry.MaxManifest)
			if body == nil || !a.sameRepository() {
				return false
			}
			manifest, err = registry.CacheManifest(a.db, repo, p.Ref, body, ctype, a.s.now())
		}
		if err == nil {
			a.w.Header().Set("Docker-Content-Digest", manifest.Digest)
			a.w.Header().Set("ETag", `"`+manifest.Digest+`"`)
			a.bytes(manifest.MediaType, manifest.Content)
			return true
		}
	case "blobs":
		if !registry.DigestPattern.MatchString(p.Ref) {
			return false
		}
		files := registry.Files{Dir: a.s.blobDir(a.n.Project)}
		if !files.HasBlob(a.db, p.Ref) && a.remote() {
			body, _ := a.dockerFetch(image, p, maxUpload)
			if body == nil || registry.ManifestDigest(body) != p.Ref || !a.sameRepository() {
				return false
			}
			id, err := files.Start()
			if err != nil {
				return false
			}
			if _, err = files.Append(id, 0, bytes.NewReader(body)); err != nil {
				return false
			}
			if _, err = files.Complete(a.db, id, p.Ref, a.s.now()); err != nil {
				return false
			}
		}
		f, err := os.Open(files.BlobPath(p.Ref))
		if err == nil {
			defer f.Close()
			a.w.Header().Set("Docker-Content-Digest", p.Ref)
			a.w.Header().Set("Content-Type", "application/octet-stream")
			a.w.Header().Set("ETag", `"`+p.Ref+`"`)
			http.ServeContent(a.w, a.r, "", time.Time{}, f)
			return true
		}
	case "tags":
		if a.remote() {
			body, ctype := a.dockerFetch(image, p, maxUpload)
			if body != nil {
				a.bytes(ctype, body)
				return true
			}
			return false
		}
		tags, err := registry.Tags(a.db, repo, "")
		if err == nil && len(tags) > 0 {
			a.json(http.StatusOK, map[string]any{"name": p.Name, "tags": tags})
			return true
		}
	}
	return false
}

const dockerManifestAccept = "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"

func (a *artReq) dockerFetch(image string, p registry.Path, limit int64) ([]byte, string) {
	base, err := upstreamBase(a.repo)
	if err != nil {
		return nil, ""
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return nil, ""
	}
	if u.Host == "registry-1.docker.io" && !strings.Contains(image, "/") {
		image = "library/" + image
	}
	if prefix := strings.Trim(u.Path, "/"); prefix != "" {
		image = prefix + "/" + image
	}
	var opts []name.Option
	if u.Scheme == "http" {
		opts = append(opts, name.Insecure)
	}
	reg, err := name.NewRegistry(u.Host, opts...)
	if err != nil {
		return nil, ""
	}
	a.s.mu.Unlock()
	defer a.s.mu.Lock()
	ctx, cancel := context.WithTimeout(a.r.Context(), upstreamClient.Timeout)
	defer cancel()
	username, password, err := a.credentials()
	if err != nil {
		return nil, ""
	}
	auth := authn.Anonymous
	if username != "" {
		auth = &authn.Basic{Username: username, Password: password}
	}
	tr, err := transport.NewWithContext(ctx, reg, auth, http.DefaultTransport, []string{"repository:" + image + ":pull"})
	if err != nil {
		return nil, ""
	}
	path := "/v2/" + escapeURLPath(image) + "/" + p.Kind + "/" + url.PathEscape(p.Ref)
	if p.Kind == "tags" {
		path = "/v2/" + escapeURLPath(image) + "/tags/list"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Scheme+"://"+u.Host+path, nil)
	if err != nil {
		return nil, ""
	}
	if p.Kind == "manifests" {
		req.Header.Set("Accept", dockerManifestAccept)
	}
	client := *upstreamClient
	client.Transport = tr
	resp, err := client.Do(req)
	if err != nil {
		return nil, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, ""
	}
	return body, resp.Header.Get("Content-Type")
}
