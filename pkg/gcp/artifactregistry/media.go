package artifactregistry

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gopkg.in/yaml.v3"
)

var (
	genericPackageID = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,254}[A-Za-z0-9])?$`)
	genericVersionID = regexp.MustCompile(`^[a-z0-9]([a-z0-9.+~:-]{0,126}[a-z0-9])?$`)
	genericFilename  = regexp.MustCompile(`^[A-Za-z0-9_.~@-]+$`)
	kfpPackageID     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{3,127}$`)
	kfpTagID         = regexp.MustCompile(`^[a-zA-Z0-9._~:@+-]{1,128}$`)
	mediaRepoPath    = regexp.MustCompile(`^(projects/[^/]+/locations/[^/]+/repositories/[^/]+)(?:/(.*))?$`)
)

func (s *Service) uploadGeneric(db *sql.DB, n repoName, data []byte, meta map[string]string, filename string) (*artifactregistrypb.GenericArtifact, error) {
	pkg, version := meta["packageId"], meta["versionId"]
	if meta["filename"] != "" {
		filename = meta["filename"]
	}
	if !genericPackageID.MatchString(pkg) || !genericVersionID.MatchString(version) || version == "latest" ||
		!genericFilename.MatchString(filename) || filename == "." || filename == ".." {
		return nil, status.Error(codes.InvalidArgument, "Invalid packageId, versionId or filename.")
	}
	if _, ok := loadFile(db, n.String(), pkg, version, filename); ok {
		return nil, status.Errorf(codes.AlreadyExists, "File %s already exists.", filename)
	}
	if _, err := s.putFileLocked(db, n.String(), pkg, version, filename, data, false); err != nil {
		return nil, err
	}
	v, err := listVersionRowsOne(db, n.String(), pkg, version)
	if err != nil {
		return nil, err
	}
	return &artifactregistrypb.GenericArtifact{
		Name:    n.String() + "/genericArtifacts/" + pkg + ":" + version,
		Version: version, CreateTime: timestamppb.New(v.Created), UpdateTime: timestamppb.New(v.Updated),
	}, nil
}

func (s *Service) serveFiles(w http.ResponseWriter, r *http.Request) bool {
	p := r.URL.EscapedPath()
	if name, ok := strings.CutPrefix(p, "/download/v1/"); ok {
		s.serveDownload(w, r, strings.TrimSuffix(name, ":download"), strings.HasSuffix(name, ":download"))
		return true
	}
	// KFP host paths relative to the repository, plus the full resource path
	// for clients using the shared port as their API endpoint.
	for _, prefix := range []string{"/kfp/v1/", "/v1/"} {
		sub, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			continue
		}
		m := mediaRepoPath.FindStringSubmatch(sub)
		if m != nil && s.serveKFP(w, r, m[1], m[2], prefix != "/v1/") {
			return true
		}
	}
	if _, ok := strings.CutPrefix(r.URL.Path, "/kfp/"); ok {
		p := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/kfp/"), "/", 3)
		if len(p) >= 2 {
			s.mu.Lock()
			_, _, n, err := s.findRepo(p[0], p[1])
			s.mu.Unlock()
			if err == nil {
				tail := ""
				if len(p) == 3 {
					tail = p[2]
				}
				if s.serveKFP(w, r, n.String(), tail, true) {
					return true
				}
			}
		}
		plain(w, 404, "Not found")
		return true
	}
	return false
}

func (s *Service) serveDownload(w http.ResponseWriter, r *http.Request, name string, valid bool) {
	a := &artReq{w: w, r: r}
	n, _, err := splitUnder(name, "files")
	if err != nil || !valid {
		a.plain(404, "Not found")
		return
	}
	if !a.read() {
		a.plain(405, "Method not allowed")
		return
	}
	if !s.allowed(w, r, downloadPermission, n.String()) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, _, f, err := (api{s}).fileLocked(name)
	if err == nil {
		if content, ok := loadFile(db, n.String(), f.Pkg, f.Version, f.Name); ok {
			a.bytes("application/octet-stream", content.Content)
			return
		}
	}
	a.plain(404, "File not found")
}

func kfpTemplate(data []byte) ([]byte, error) {
	if !bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		return data, nil
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	for _, f := range z.File {
		if path.Base(f.Name) != "pipeline_spec.yaml" || f.UncompressedSize64 > maxUpload {
			continue
		}
		reader, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		return io.ReadAll(io.LimitReader(reader, maxUpload+1))
	}
	return nil, status.Error(codes.InvalidArgument, "The archive needs pipeline_spec.yaml.")
}

func (s *Service) uploadKFP(db *sql.DB, n repoName, data []byte, meta map[string]string) (string, string, error) {
	spec, err := kfpTemplate(data)
	if err != nil || len(spec) > maxUpload {
		return "", "", status.Error(codes.InvalidArgument, "Invalid pipeline template archive.")
	}
	type pipelineSpec struct {
		PipelineInfo      struct{ Name string } `yaml:"pipelineInfo"`
		PipelineInfoSnake struct{ Name string } `yaml:"pipeline_info"`
	}
	var pipeline struct {
		pipelineSpec `yaml:",inline"`
		Spec         pipelineSpec `yaml:"pipeline_spec"`
		SpecCamel    pipelineSpec `yaml:"pipelineSpec"`
	}
	if err := yaml.Unmarshal(spec, &pipeline); err != nil {
		return "", "", status.Error(codes.InvalidArgument, "Invalid pipeline template YAML.")
	}
	pkg := pipeline.PipelineInfo.Name
	for _, candidate := range []string{pipeline.PipelineInfoSnake.Name, pipeline.Spec.PipelineInfo.Name,
		pipeline.Spec.PipelineInfoSnake.Name, pipeline.SpecCamel.PipelineInfo.Name} {
		if pkg == "" {
			pkg = candidate
		}
	}
	if !kfpPackageID.MatchString(pkg) {
		return "", "", status.Error(codes.InvalidArgument, "Invalid pipelineInfo.name.")
	}
	var tags []string
	if tagList := meta["tags"]; tagList != "" {
		tags = strings.Split(tagList, ",")
	}
	if len(tags) > 8 {
		return "", "", status.Error(codes.InvalidArgument, "A pipeline template takes up to eight tags.")
	}
	for _, tag := range tags {
		if !kfpTagID.MatchString(tag) {
			return "", "", status.Errorf(codes.InvalidArgument, "Invalid pipeline tag %q.", tag)
		}
	}
	version := "sha256:" + shaHex(spec)
	tx, err := db.Begin()
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	if _, err := s.putFileLocked(tx, n.String(), pkg, version, "pipeline_spec.yaml", spec, false); err != nil {
		return "", "", err
	}
	if description, ok := meta["description"]; ok {
		if _, err := tx.Exec(`UPDATE ar_versions SET description = ? WHERE repo = ? AND package = ? AND version = ?`,
			description, n.String(), pkg, version); err != nil {
			return "", "", err
		}
	}
	for _, tag := range tags {
		if err := setPackageTag(tx, n.String(), pkg, tag, version); err != nil {
			return "", "", err
		}
	}
	return pkg, version, tx.Commit()
}

func (s *Service) serveKFP(w http.ResponseWriter, r *http.Request, parent, tail string, hostPath bool) bool {
	upload := r.Method == http.MethodPost && (tail == "" || tail == "kfpArtifacts:create")
	pkg, ref, download := strings.Cut(tail, "/")
	if strings.HasSuffix(ref, ":download") {
		if pkg == "packages" {
			pkg, ref, download = strings.Cut(ref, "/")
			ref = strings.TrimPrefix(ref, "versions/")
			ref = strings.TrimPrefix(ref, "tags/")
		}
		ref = strings.TrimSuffix(ref, ":download")
	} else if !hostPath && (pkg == "packages" || pkg == "files" || pkg == "rules" || pkg == "attachments") {
		download = false
	}
	download = download && (r.Method == http.MethodGet || r.Method == http.MethodHead) && !strings.Contains(ref, "/")
	if !upload && !download {
		return false
	}
	s.mu.Lock()
	db, repo, err := s.repoLocked(parent)
	if err != nil || repo.Format != artifactregistrypb.Repository_KFP {
		s.mu.Unlock()
		return false
	}
	n, _ := parseRepo(repo.Name)
	a := &artReq{s: s, w: w, r: r, db: db, repo: repo, n: n}
	permission := downloadPermission
	if upload {
		permission = uploadPermission
	}
	if !s.allowed(w, r, permission, n.String()) {
		s.mu.Unlock()
		return true
	}
	if download {
		defer s.mu.Unlock()
		if tag := packageTags(db, repo.Name, pkg)[ref]; tag != "" {
			ref = tag
		}
		if f, ok := loadFile(db, repo.Name, pkg, ref, "pipeline_spec.yaml"); ok {
			a.bytes("application/yaml", f.Content)
		} else {
			a.plain(404, "Pipeline template not found")
		}
		return true
	}
	s.mu.Unlock()
	if !a.writable() {
		return true
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxUpload+1))
	if err != nil || len(body) > maxUpload {
		a.plain(413, "The upload is larger than 512 MiB.")
		return true
	}
	meta, data, _, err := uploadParts(r, body)
	if err != nil {
		a.plain(400, "Invalid multipart upload")
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !a.sameRepository() {
		a.plain(404, "Repository not found")
		return true
	}
	pkg, ref, err = s.uploadKFP(db, n, data, meta)
	if err != nil {
		a.plain(400, status.Convert(err).Message())
		return true
	}
	a.bytes("text/plain; charset=utf-8", []byte(pkg+"/"+ref))
	return true
}
