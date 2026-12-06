package run

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"cloud.google.com/go/run/apiv2/runpb"
	buildv1 "google.golang.org/api/cloudbuild/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

type sourceRuntime interface {
	BuildDockerfile(context.Context, string, string, *bytes.Buffer) error
	Push(context.Context, string, *bytes.Buffer) (string, error)
}

func (s *Service) prepareSource(ctx context.Context, n serviceName, svc *runpb.Service) error {
	cfg := svc.GetBuildConfig()
	if cfg.GetSourceLocation() == "" || cfg.GetName() != "" {
		return nil
	}
	path, ok := strings.CutPrefix(cfg.SourceLocation, "gs://")
	bucket, object, found := strings.Cut(path, "/")
	if !ok || !found || bucket == "" || object == "" {
		return fmt.Errorf("build source must be a gs://BUCKET/OBJECT URL")
	}
	var generation int64
	if name, gen, ok := strings.Cut(object, "#"); ok {
		var err error
		generation, err = strconv.ParseInt(gen, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid source generation %q", gen)
		}
		object = name
	}
	image := cfg.ImageUri
	if image == "" {
		image = n.Location + "-docker.pkg.dev/" + n.Project + "/cloud-run-source-deploy/" + n.ID + ":" + randomUUID()
	}
	req := &runpb.SubmitBuildRequest{
		Parent: n.parent(), ImageUri: image, ServiceAccount: cfg.ServiceAccount,
		Source: &runpb.SubmitBuildRequest_StorageSource{StorageSource: &runpb.StorageSource{Bucket: bucket, Object: object, Generation: generation}},
	}
	build := newBuild(req, n.Project)
	s.mu.Lock()
	db, err := s.db(n.Project)
	if err == nil {
		err = saveBuild(db, build)
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.runBuild(ctx, req, build)
	s.mu.Lock()
	err = saveBuild(db, build)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if build.Status != "SUCCESS" {
		return fmt.Errorf("source build failed: %s", build.StatusDetail)
	}
	cfg.Name, cfg.ImageUri = build.Name, image
	svc.Template.Containers[ingressIndex(svc.Template.Containers)].Image = image
	return nil
}

func newBuild(req *runpb.SubmitBuildRequest, project string) *buildv1.Build {
	id := randomUUID()
	return &buildv1.Build{Name: req.Parent + "/builds/" + id, Id: id, ProjectId: project, Status: "QUEUED", Images: []string{req.ImageUri}}
}

func (s *Service) runBuild(ctx context.Context, req *runpb.SubmitBuildRequest, build *buildv1.Build) {
	digest, err := s.buildImage(ctx, req.GetStorageSource(), req.ImageUri, req.GetBuildpackBuild())
	if err != nil {
		build.Status, build.StatusDetail = "FAILURE", err.Error()
		return
	}
	build.Status = "SUCCESS"
	build.Results = &buildv1.Results{Images: []*buildv1.BuiltImage{{Name: req.ImageUri, Digest: digest}}}
}

func (s *Service) buildImage(ctx context.Context, source *runpb.StorageSource, image string, pack *runpb.SubmitBuildRequest_BuildpacksBuild) (string, error) {
	runtime, ok := s.opts.Runtime.(sourceRuntime)
	if !ok || s.opts.ReadSource == nil || s.opts.PrepareBuildImage == nil {
		return "", fmt.Errorf("Cloud Run source builds need Docker, Cloud Storage, and local Artifact Registry")
	}
	dir, err := os.MkdirTemp(s.stateDir, "run-build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	body, _, err := s.opts.ReadSource(source.GetBucket(), source.GetObject(), source.GetGeneration())
	if err != nil {
		return "", fmt.Errorf("read source archive: %w", err)
	}
	defer body.Close()
	if err := unpackSource(dir, body); err != nil {
		return "", fmt.Errorf("unpack source archive: %w", err)
	}
	target, err := s.opts.PrepareBuildImage(ctx, image)
	if err != nil {
		return "", err
	}
	var log bytes.Buffer
	if _, err := os.Stat(filepath.Join(dir, "Dockerfile")); err == nil {
		err = runtime.BuildDockerfile(ctx, dir, target, &log)
		if err != nil {
			return "", err
		}
	} else if pack != nil {
		if err := s.opts.Runtime.Build(ctx, dir, target, pack.EnvironmentVariables, &log); err != nil {
			return "", fmt.Errorf("buildpacks build failed: %w", err)
		}
	} else {
		return "", fmt.Errorf("the source archive needs a Dockerfile")
	}
	return runtime.Push(ctx, target, &log)
}

const maxSourceBytes = 256 << 20

func unpackSource(dir string, body io.Reader) error {
	raw, err := io.ReadAll(io.LimitReader(body, maxSourceBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxSourceBytes {
		return fmt.Errorf("source archive exceeds 256 MiB")
	}
	remaining := int64(maxSourceBytes)
	write := func(name string, mode os.FileMode, size int64, data io.Reader) error {
		if !filepath.IsLocal(name) || size < 0 || size > remaining {
			return fmt.Errorf("invalid or oversized source entry %q", name)
		}
		path := filepath.Join(dir, name)
		if mode.IsDir() {
			return os.MkdirAll(path, 0755)
		}
		if !mode.IsRegular() {
			return fmt.Errorf("source entry %q is not a regular file", name)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644|mode.Perm()&0111)
		if err != nil {
			return err
		}
		_, err = io.CopyN(f, data, size)
		closeErr := f.Close()
		remaining -= size
		if err != nil {
			return err
		}
		return closeErr
	}
	if archive, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw))); err == nil {
		for _, f := range archive.File {
			data, err := f.Open()
			if err != nil {
				return err
			}
			err = write(f.Name, f.Mode(), int64(f.UncompressedSize64), data)
			data.Close()
			if err != nil {
				return err
			}
		}
		return nil
	}
	compressed, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer compressed.Close()
	archive := tar.NewReader(compressed)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := write(header.Name, header.FileInfo().Mode(), header.Size, archive); err != nil {
			return err
		}
	}
}

func buildOperation(build *buildv1.Build) map[string]any {
	parent, _, _ := strings.Cut(build.Name, "/builds/")
	out := map[string]any{
		"name":     parent + "/operations/" + build.Id,
		"metadata": map[string]any{"@type": "type.googleapis.com/google.devtools.cloudbuild.v1.BuildOperationMetadata", "build": build},
	}
	switch build.Status {
	case "SUCCESS":
		raw, _ := json.Marshal(build)
		var response map[string]any
		json.Unmarshal(raw, &response)
		response["@type"] = "type.googleapis.com/google.devtools.cloudbuild.v1.Build"
		out["done"], out["response"] = true, response
	case "FAILURE":
		out["done"], out["error"] = true, map[string]any{"code": 3, "message": build.StatusDetail}
	}
	return out
}

func (s *Service) serveSubmitBuild(w http.ResponseWriter, r *http.Request) {
	parent, _ := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v2/"), "/builds:submit")
	project, _, err := parseParent(parent)
	if err != nil || r.Method != http.MethodPost {
		domainError(w, 400, "BadRequest", "Invalid SubmitBuild request.")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	req := &runpb.SubmitBuildRequest{}
	if err != nil || protojson.Unmarshal(raw, req) != nil || req.GetStorageSource().GetBucket() == "" ||
		req.GetStorageSource().GetObject() == "" || req.GetImageUri() == "" {
		domainError(w, 400, "BadRequest", "A build needs storageSource and imageUri.")
		return
	}
	req.Parent = parent
	result, err := s.submitBuild(req, project)
	if err != nil {
		domainError(w, 500, "InternalError", err.Error())
		return
	}
	jsonResponse(w, 200, map[string]any{"buildOperation": result})
}

func (s *Service) submitBuild(req *runpb.SubmitBuildRequest, project string) (map[string]any, error) {
	build := newBuild(req, project)
	s.mu.Lock()
	db, err := s.db(project)
	if err == nil {
		err = saveBuild(db, build)
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	queued := *build
	result := buildOperation(&queued)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runBuild(s.ctx, req, build)
		s.mu.Lock()
		defer s.mu.Unlock()
		saveBuild(db, build)
	}()
	return result, nil
}

func saveBuild(db *sql.DB, build *buildv1.Build) error {
	raw, err := json.Marshal(build)
	if err != nil {
		return err
	}
	_, err = db.Exec("INSERT INTO run_builds (name, spec) VALUES (?, ?) ON CONFLICT(name) DO UPDATE SET spec=excluded.spec", build.Name, raw)
	return err
}

// BuildHandler serves the Cloud Build operation and build reads used by gcloud.
func (s *Service) BuildHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/cloudbuild"), "/v1/")
		parts := strings.Split(name, "/")
		if r.Method == http.MethodGet && len(parts) == 5 && parts[4] == "defaultServiceAccount" {
			project, _, err := parseParent(strings.Join(parts[:4], "/"))
			if err != nil {
				domainError(w, 400, "BadRequest", err.Error())
				return
			}
			jsonResponse(w, 200, &buildv1.DefaultServiceAccount{
				Name: name, ServiceAccountEmail: "projects/" + project + "/serviceAccounts/" + computeServiceAccount(project),
			})
			return
		}
		if r.Method == http.MethodPost && len(parts) == 5 && parts[4] == "builds" {
			s.serveCreateBuild(w, r, strings.Join(parts[:4], "/"))
			return
		}
		if r.Method != http.MethodGet || len(parts) != 6 || parts[0] != "projects" || parts[2] != "locations" ||
			parts[4] != "operations" && parts[4] != "builds" {
			http.NotFound(w, r)
			return
		}
		project, _, err := parseParent(strings.Join(parts[:4], "/"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		db, err := s.db(project)
		if err != nil {
			domainError(w, 500, "InternalError", err.Error())
			return
		}
		var raw []byte
		err = db.QueryRow("SELECT spec FROM run_builds WHERE name = ?", strings.Join(parts[:4], "/")+"/builds/"+parts[5]).Scan(&raw)
		if err != nil {
			domainError(w, 404, "NotFound", "Build "+parts[5]+" was not found.")
			return
		}
		if parts[4] == "builds" {
			jsonResponse(w, 200, json.RawMessage(raw))
			return
		}
		var build buildv1.Build
		if err := json.Unmarshal(raw, &build); err != nil {
			domainError(w, 500, "InternalError", err.Error())
			return
		}
		jsonResponse(w, 200, buildOperation(&build))
	})
}

// serveCreateBuild accepts the storage-backed Dockerfile build sent by older gcloud versions.
func (s *Service) serveCreateBuild(w http.ResponseWriter, r *http.Request, parent string) {
	project, _, err := parseParent(parent)
	var build buildv1.Build
	if err != nil || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&build) != nil ||
		build.Source == nil || build.Source.StorageSource == nil || len(build.Images) != 1 {
		domainError(w, 400, "BadRequest", "A source build needs storageSource and one image.")
		return
	}
	src := build.Source.StorageSource
	req := &runpb.SubmitBuildRequest{
		Parent: parent, ImageUri: build.Images[0], ServiceAccount: build.ServiceAccount,
		Source: &runpb.SubmitBuildRequest_StorageSource{StorageSource: &runpb.StorageSource{
			Bucket: src.Bucket, Object: src.Object, Generation: src.Generation,
		}},
	}
	result, err := s.submitBuild(req, project)
	if err != nil {
		domainError(w, 500, "InternalError", err.Error())
		return
	}
	jsonResponse(w, 200, result)
}
