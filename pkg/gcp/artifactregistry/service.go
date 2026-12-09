// Package artifactregistry emulates Artifact Registry: repositories, and a
// Docker registry that docker push and pull work against. Images pushed to
// localhost:PORT/PROJECT/REPOSITORY/IMAGE are the ones Google Cloud would
// hold at LOCATION-docker.pkg.dev/PROJECT/REPOSITORY/IMAGE, and Cloud Run
// in gcp-local deploys them from there.
package artifactregistry

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/lro"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
	"github.com/6cclab/stackyard/pkg/local"
	"github.com/6cclab/stackyard/pkg/registry"
)

const migrationKey = "artifactregistry"

var migrations = []string{`
CREATE TABLE ar_repositories (
	name TEXT PRIMARY KEY,
	spec TEXT NOT NULL
);
` + registry.Schema + lro.Schema("ar_operations"), genericSchema, aptKeySchema}

// blobGrace is how long an unreferenced blob is kept: long enough for the
// push that uploaded it to send its manifest.
const blobGrace = time.Hour

// Service is the Artifact Registry API and the Docker registry.
type Service struct {
	artifactregistrypb.UnimplementedArtifactRegistryServer
	iampb.UnimplementedIAMPolicyServer
	*lro.Store

	stateDir string
	now      func() time.Time

	mu  sync.Mutex
	dbs map[string]*sql.DB

	wrapAPI     func(http.Handler) http.Handler
	connections Connections
}

// SetAPIGuard wraps the Admin API (gRPC, and REST under /v1/), which gcp-local
// guards when it enforces IAM. SetConnections supplies format authorization.
// Call it before Handler.
func (s *Service) SetAPIGuard(wrap func(http.Handler) http.Handler) { s.wrapAPI = wrap }

// Open opens the service. now is the clock; nil means time.Now.
func Open(stateDir string, now func() time.Time) (*Service, error) {
	if now == nil {
		now = time.Now
	}
	s := &Service{stateDir: stateDir, now: now, dbs: map[string]*sql.DB{}}
	s.Store = &lro.Store{Table: "ar_operations", Lock: &s.mu, DB: s.db}
	return s, nil
}

// Close closes the databases.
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

// Handler serves the API (gRPC, and REST under /v1/) and the Docker
// registry under /v2/.
func (s *Service) Handler() (http.Handler, error) {
	g := grpc.NewServer()
	srv := api{s}
	artifactregistrypb.RegisterArtifactRegistryServer(g, srv)
	longrunningpb.RegisterOperationsServer(g, s.Store)
	iampb.RegisterIAMPolicyServer(g, s)
	r := &rest.Handler{}
	if err := r.Register(artifactregistrypb.File_google_devtools_artifactregistry_v1_service_proto.Services().Get(0), srv); err != nil {
		return nil, err
	}
	// Artifact Registry's service config routes operations under /v1/; the
	// shared protos annotate other paths.
	ops := longrunningpb.File_google_longrunning_operations_proto.Services().ByName("Operations").Methods()
	if err := r.AddRule(ops.ByName("GetOperation"), &annotations.HttpRule{Pattern: &annotations.HttpRule_Get{Get: "/v1/{name=projects/*/locations/*/operations/*}"}}, s.Store); err != nil {
		return nil, err
	}
	api := rest.Mux(g, r)
	if s.wrapAPI != nil {
		api = s.wrapAPI(api)
	}
	docker := s.dockerRegistry()
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v2" || strings.HasPrefix(req.URL.Path, "/v2/") {
			if !s.serveDockerPull(w, req) {
				docker.ServeHTTP(w, req)
			}
			return
		}
		if s.serveAptKeys(w, req) || s.serveNative(w, req) {
			return
		}
		api.ServeHTTP(w, req)
	}), nil
}

func (s *Service) db(project string) (*sql.DB, error) {
	if db, ok := s.dbs[project]; ok {
		return db, nil
	}
	db, err := gcplocal.OpenProjectDB(s.stateDir, project)
	if err != nil {
		return nil, err
	}
	if err := local.Migrate(db, migrationKey, migrations); err != nil {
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

// blobDir holds a project's blobs, by digest, and its uploads in progress.
func (s *Service) blobDir(project string) string {
	return filepath.Join(gcplocal.ProjectDir(s.stateDir, project), "artifactregistry")
}

func (s *Service) blobPath(project, digest string) string {
	return registry.BlobPath(s.blobDir(project), digest)
}

// ---- Repositories ----

func (s *Service) repoLocked(name string) (*sql.DB, *artifactregistrypb.Repository, error) {
	n, err := parseRepo(name)
	if err != nil {
		return nil, nil, err
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, nil, err
	}
	var spec string
	err = db.QueryRow(`SELECT spec FROM ar_repositories WHERE name = ?`, n.String()).Scan(&spec)
	if err == sql.ErrNoRows {
		return db, nil, status.Errorf(codes.NotFound, "Repository %q not found.", n.String())
	}
	if err != nil {
		return nil, nil, err
	}
	repo := &artifactregistrypb.Repository{}
	if err := protojson.Unmarshal([]byte(spec), repo); err != nil {
		return nil, nil, err
	}
	return db, repo, nil
}

func saveRepo(db *sql.DB, repo *artifactregistrypb.Repository) error {
	data, err := protojson.Marshal(repo)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO ar_repositories (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, repo.Name, string(data))
	return err
}

// withSize fills a repository's size: its images' distinct blobs and
// manifests.
func withSize(db *sql.DB, repo *artifactregistrypb.Repository) *artifactregistrypb.Repository {
	repo = proto.Clone(repo).(*artifactregistrypb.Repository)
	rows, err := db.Query(`SELECT media_type, content FROM ar_manifests WHERE repo = ?`, repo.Name)
	if err != nil {
		return repo
	}
	defer rows.Close()
	seen := map[string]bool{}
	var size int64
	for rows.Next() {
		var mt string
		var content []byte
		rows.Scan(&mt, &content)
		size += int64(len(content))
		m, _, err := parseManifest(content, mt)
		if err != nil {
			continue
		}
		for _, b := range m.blobs() {
			if !seen[b.Digest] {
				seen[b.Digest] = true
				size += b.Size
			}
		}
	}
	repo.SizeBytes = size
	return repo
}

// operation records a finished long-running operation, as Terraform polls
// one for creates and deletes.
func (s *Service) operationLocked(db *sql.DB, project, location string, res proto.Message) (*longrunningpb.Operation, error) {
	op := &longrunningpb.Operation{Name: "projects/" + project + "/locations/" + location + "/operations/" + uuid.NewString()}
	if err := s.SaveLocked(db, op); err != nil {
		return nil, err
	}
	if err := s.FinishLocked(db, op, res, nil); err != nil {
		return nil, err
	}
	return op, nil
}

func (s *Service) CreateRepository(_ context.Context, r *artifactregistrypb.CreateRepositoryRequest) (*longrunningpb.Operation, error) {
	if _, _, err := parseLocation(r.GetParent()); err != nil {
		return nil, err
	}
	n, err := parseRepo(r.GetParent() + "/repositories/" + r.GetRepositoryId())
	if err != nil {
		return nil, err
	}
	repo := proto.Clone(r.GetRepository()).(*artifactregistrypb.Repository)
	if repo == nil {
		repo = &artifactregistrypb.Repository{}
	}
	repo.Name = n.String()
	if err := fillRepo(repo, n); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, existing, err := s.repoLocked(repo.Name)
	if existing != nil {
		return nil, status.Errorf(codes.AlreadyExists, "Repository %q already exists.", repo.Name)
	}
	if db == nil {
		return nil, err
	}
	now := timestamppb.New(s.now())
	repo.CreateTime, repo.UpdateTime = now, now
	if err := saveRepo(db, repo); err != nil {
		return nil, err
	}
	return s.operationLocked(db, n.Project, n.Location, repo)
}

// fillRepo checks a repository's settings and fills Artifact Registry's
// defaults.
func fillRepo(repo *artifactregistrypb.Repository, n repoName) error {
	if repo.Format == artifactregistrypb.Repository_FORMAT_UNSPECIFIED {
		return status.Error(codes.InvalidArgument, "The repository needs a format, like DOCKER.")
	}
	if repo.Mode == artifactregistrypb.Repository_MODE_UNSPECIFIED {
		repo.Mode = artifactregistrypb.Repository_STANDARD_REPOSITORY
	}
	switch repo.Mode {
	case artifactregistrypb.Repository_STANDARD_REPOSITORY:
	case artifactregistrypb.Repository_REMOTE_REPOSITORY, artifactregistrypb.Repository_VIRTUAL_REPOSITORY:
		// Stored, so Terraform can manage them; the registry serves only
		// standard repositories.
	default:
		return status.Errorf(codes.InvalidArgument, "Invalid mode %s.", repo.Mode)
	}
	repo.RegistryUri = registryURI(repo, n)
	return nil
}

// registryURI is where a repository's artifacts live in Google Cloud.
func registryURI(repo *artifactregistrypb.Repository, n repoName) string {
	kind := strings.ToLower(repo.Format.String())
	if repo.Format == artifactregistrypb.Repository_KFP {
		kind = "kfp"
	}
	return n.Location + "-" + kind + ".pkg.dev/" + n.Project + "/" + n.ID
}

func (s *Service) GetRepository(_ context.Context, r *artifactregistrypb.GetRepositoryRequest) (*artifactregistrypb.Repository, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	return withSize(db, repo), nil
}

func (s *Service) ListRepositories(_ context.Context, r *artifactregistrypb.ListRepositoriesRequest) (*artifactregistrypb.ListRepositoriesResponse, error) {
	project, _, err := parseLocation(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	prefix := r.GetParent() + "/repositories/"
	rows, err := db.Query(`SELECT name FROM ar_repositories WHERE name > ? AND name < ? ORDER BY name`, prefix, prefix+"\xff")
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListRepositoriesResponse{NextPageToken: next}
	for _, n := range pg {
		_, repo, err := s.repoLocked(n)
		if err != nil {
			return nil, err
		}
		out.Repositories = append(out.Repositories, withSize(db, repo))
	}
	return out, nil
}

// page returns the names after token, at most size of them, and the next
// token.
func page(names []string, size int32, token string) ([]string, string) {
	if size <= 0 || size > 1000 {
		size = 1000
	}
	start := sort.SearchStrings(names, token)
	if start < len(names) && names[start] == token {
		start++
	}
	end := min(len(names), start+int(size))
	next := ""
	if end < len(names) {
		next = names[end-1]
	}
	return names[start:end], next
}

func (s *Service) UpdateRepository(_ context.Context, r *artifactregistrypb.UpdateRepositoryRequest) (*artifactregistrypb.Repository, error) {
	in := r.GetRepository()
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	upd := proto.Clone(repo).(*artifactregistrypb.Repository)
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"description", "labels", "docker_config", "cleanup_policies", "cleanup_policy_dry_run",
			"virtual_repository_config", "remote_repository_config", "vulnerability_scanning_config"}
	}
	if err := rest.ApplyMask(upd, in, paths, "name", "format", "mode", "create_time", "kms_key_name"); err != nil {
		return nil, err
	}
	n, _ := parseRepo(upd.Name)
	if err := fillRepo(upd, n); err != nil {
		return nil, err
	}
	upd.UpdateTime = timestamppb.New(s.now())
	if err := saveRepo(db, upd); err != nil {
		return nil, err
	}
	return withSize(db, upd), nil
}

// DeleteRepository deletes a repository and every image in it.
func (s *Service) DeleteRepository(_ context.Context, r *artifactregistrypb.DeleteRepositoryRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	for _, q := range []string{`DELETE FROM ar_manifests WHERE repo = ?`, `DELETE FROM ar_tags WHERE repo = ?`, `DELETE FROM ar_repositories WHERE name = ?`} {
		if _, err := db.Exec(q, repo.Name); err != nil {
			return nil, err
		}
	}
	for _, table := range genericTables {
		col := "repo"
		if _, err := db.Exec(`DELETE FROM `+table+` WHERE `+col+` = ?`, repo.Name); err != nil {
			return nil, err
		}
	}
	iampolicy.Delete(db, repo.Name)
	n, _ := parseRepo(repo.Name)
	s.collectLocked(db, n.Project)
	return s.operationLocked(db, n.Project, n.Location, &emptypb.Empty{})
}

// ---- Images: what docker push stored ----

type storedManifest struct {
	image, digest, mediaType string
	content                  []byte
	created                  time.Time
	tags                     []string
}

func (s *Service) manifestsLocked(db *sql.DB, repo, image string) ([]storedManifest, error) {
	q := `SELECT image, digest, media_type, content, created FROM ar_manifests WHERE repo = ?`
	args := []any{repo}
	if image != "" {
		q += ` AND image = ?`
		args = append(args, image)
	}
	rows, err := db.Query(q+` ORDER BY image, digest`, args...)
	if err != nil {
		return nil, err
	}
	var out []storedManifest
	for rows.Next() {
		var m storedManifest
		var created string
		if err := rows.Scan(&m.image, &m.digest, &m.mediaType, &m.content, &created); err != nil {
			rows.Close()
			return nil, err
		}
		m.created, _ = time.Parse(time.RFC3339Nano, created)
		out = append(out, m)
	}
	rows.Close()
	tags, err := db.Query(`SELECT image, digest, tag FROM ar_tags WHERE repo = ? ORDER BY tag`, repo)
	if err != nil {
		return nil, err
	}
	defer tags.Close()
	byKey := map[string][]string{}
	for tags.Next() {
		var img, d, tag string
		tags.Scan(&img, &d, &tag)
		byKey[img+"@"+d] = append(byKey[img+"@"+d], tag)
	}
	for i := range out {
		out[i].tags = byKey[out[i].image+"@"+out[i].digest]
	}
	return out, nil
}

// dockerImage describes a stored manifest as the API does.
func dockerImage(n repoName, m storedManifest) *artifactregistrypb.DockerImage {
	img := &artifactregistrypb.DockerImage{
		Name:       n.String() + "/dockerImages/" + packageID(m.image) + "@" + m.digest,
		Uri:        n.host() + "/" + n.Project + "/" + n.ID + "/" + m.image + "@" + m.digest,
		Tags:       m.tags,
		MediaType:  m.mediaType,
		UploadTime: timestamppb.New(m.created), UpdateTime: timestamppb.New(m.created),
		ImageSizeBytes: int64(len(m.content)),
	}
	if parsed, _, err := parseManifest(m.content, m.mediaType); err == nil {
		for _, b := range parsed.blobs() {
			img.ImageSizeBytes += b.Size
		}
		for _, d := range parsed.Manifests {
			img.ImageSizeBytes += d.Size
		}
		img.ArtifactType = parsed.ArtifactType
	}
	return img
}

func (s *Service) ListDockerImages(_ context.Context, r *artifactregistrypb.ListDockerImagesRequest) (*artifactregistrypb.ListDockerImagesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	n, _ := parseRepo(repo.Name)
	ms, err := s.manifestsLocked(db, repo.Name, "")
	if err != nil {
		return nil, err
	}
	byName := map[string]*artifactregistrypb.DockerImage{}
	var names []string
	for _, m := range ms {
		img := dockerImage(n, m)
		byName[img.Name] = img
		names = append(names, img.Name)
	}
	sort.Strings(names)
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListDockerImagesResponse{NextPageToken: next}
	for _, name := range pg {
		out.DockerImages = append(out.DockerImages, byName[name])
	}
	return out, nil
}

func (s *Service) GetDockerImage(_ context.Context, r *artifactregistrypb.GetDockerImageRequest) (*artifactregistrypb.DockerImage, error) {
	n, id, err := splitUnder(r.GetName(), "dockerImages")
	if err != nil {
		return nil, err
	}
	image, digest, err := splitDockerImage(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(n.String())
	if err != nil {
		return nil, err
	}
	ms, err := s.manifestsLocked(db, repo.Name, image)
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		if m.digest == digest {
			return dockerImage(n, m), nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "Docker image %q not found.", r.GetName())
}

// ---- Packages, versions and tags: the same images, generically ----

func (s *Service) packageLocked(name string) (*sql.DB, repoName, string, error) {
	n, pkg, err := splitUnder(name, "packages")
	if err != nil {
		return nil, n, "", err
	}
	image, err := imageOf(pkg)
	if err != nil {
		return nil, n, "", err
	}
	db, _, err := s.repoLocked(n.String())
	if err != nil {
		return nil, n, "", err
	}
	var count int
	db.QueryRow(`SELECT COUNT(*) FROM ar_manifests WHERE repo = ? AND image = ?`, n.String(), image).Scan(&count)
	if count == 0 {
		return nil, n, "", status.Errorf(codes.NotFound, "Package %q not found.", name)
	}
	return db, n, image, nil
}

func packageOf(n repoName, image string, ms []storedManifest) *artifactregistrypb.Package {
	p := &artifactregistrypb.Package{Name: n.String() + "/packages/" + packageID(image), DisplayName: image}
	for _, m := range ms {
		if m.image != image {
			continue
		}
		if p.CreateTime == nil || m.created.Before(p.CreateTime.AsTime()) {
			p.CreateTime = timestamppb.New(m.created)
		}
		if p.UpdateTime == nil || m.created.After(p.UpdateTime.AsTime()) {
			p.UpdateTime = timestamppb.New(m.created)
		}
	}
	return p
}

func (s *Service) ListPackages(_ context.Context, r *artifactregistrypb.ListPackagesRequest) (*artifactregistrypb.ListPackagesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, repo, err := s.repoLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	n, _ := parseRepo(repo.Name)
	ms, err := s.manifestsLocked(db, repo.Name, "")
	if err != nil {
		return nil, err
	}
	var images []string
	for _, m := range ms {
		if len(images) == 0 || images[len(images)-1] != m.image {
			images = append(images, m.image)
		}
	}
	pg, next := page(images, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListPackagesResponse{NextPageToken: next}
	for _, img := range pg {
		out.Packages = append(out.Packages, packageOf(n, img, ms))
	}
	return out, nil
}

func (s *Service) GetPackage(_ context.Context, r *artifactregistrypb.GetPackageRequest) (*artifactregistrypb.Package, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, image, err := s.packageLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	ms, err := s.manifestsLocked(db, n.String(), image)
	if err != nil {
		return nil, err
	}
	return packageOf(n, image, ms), nil
}

// DeletePackage deletes an image: every manifest and tag of it.
func (s *Service) DeletePackage(_ context.Context, r *artifactregistrypb.DeletePackageRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, image, err := s.packageLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	db.Exec(`DELETE FROM ar_tags WHERE repo = ? AND image = ?`, n.String(), image)
	db.Exec(`DELETE FROM ar_manifests WHERE repo = ? AND image = ?`, n.String(), image)
	s.collectLocked(db, n.Project)
	return s.operationLocked(db, n.Project, n.Location, &emptypb.Empty{})
}

func versionOf(n repoName, m storedManifest, full bool) *artifactregistrypb.Version {
	pkg := n.String() + "/packages/" + packageID(m.image)
	v := &artifactregistrypb.Version{Name: pkg + "/versions/" + m.digest,
		CreateTime: timestamppb.New(m.created), UpdateTime: timestamppb.New(m.created)}
	if full {
		for _, t := range m.tags {
			v.RelatedTags = append(v.RelatedTags, &artifactregistrypb.Tag{Name: pkg + "/tags/" + t, Version: v.Name})
		}
	}
	return v
}

func (s *Service) ListVersions(_ context.Context, r *artifactregistrypb.ListVersionsRequest) (*artifactregistrypb.ListVersionsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, image, err := s.packageLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	ms, err := s.manifestsLocked(db, n.String(), image)
	if err != nil {
		return nil, err
	}
	byDigest := map[string]storedManifest{}
	var digests []string
	for _, m := range ms {
		byDigest[m.digest] = m
		digests = append(digests, m.digest)
	}
	pg, next := page(digests, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListVersionsResponse{NextPageToken: next}
	for _, d := range pg {
		out.Versions = append(out.Versions, versionOf(n, byDigest[d], r.GetView() == artifactregistrypb.VersionView_FULL))
	}
	return out, nil
}

func (s *Service) versionLocked(name string) (*sql.DB, repoName, storedManifest, error) {
	pkgName, digest, ok := strings.Cut(name, "/versions/")
	if !ok || !digestPattern.MatchString(digest) {
		return nil, repoName{}, storedManifest{}, status.Errorf(codes.InvalidArgument, "Invalid version %q: use PACKAGE_NAME/versions/sha256:DIGEST.", name)
	}
	db, n, image, err := s.packageLocked(pkgName)
	if err != nil {
		return nil, n, storedManifest{}, err
	}
	ms, err := s.manifestsLocked(db, n.String(), image)
	if err != nil {
		return nil, n, storedManifest{}, err
	}
	for _, m := range ms {
		if m.digest == digest {
			return db, n, m, nil
		}
	}
	return nil, n, storedManifest{}, status.Errorf(codes.NotFound, "Version %q not found.", name)
}

func (s *Service) GetVersion(_ context.Context, r *artifactregistrypb.GetVersionRequest) (*artifactregistrypb.Version, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, n, m, err := s.versionLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	return versionOf(n, m, r.GetView() == artifactregistrypb.VersionView_FULL), nil
}

// DeleteVersion deletes a manifest. A tagged one needs force, which deletes
// its tags too.
func (s *Service) DeleteVersion(_ context.Context, r *artifactregistrypb.DeleteVersionRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, m, err := s.versionLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	if len(m.tags) > 0 && !r.GetForce() {
		return nil, status.Errorf(codes.FailedPrecondition, "Version %s is tagged %s: delete its tags first, or set force.", m.digest, strings.Join(m.tags, ", "))
	}
	if err := s.deleteManifestLocked(db, n, m.image, m.digest); err != nil {
		return nil, err
	}
	return s.operationLocked(db, n.Project, n.Location, &emptypb.Empty{})
}

func (s *Service) deleteManifestLocked(db *sql.DB, n repoName, image, digest string) error {
	if _, err := db.Exec(`DELETE FROM ar_tags WHERE repo = ? AND image = ? AND digest = ?`, n.String(), image, digest); err != nil {
		return err
	}
	if _, err := db.Exec(`DELETE FROM ar_manifests WHERE repo = ? AND image = ? AND digest = ?`, n.String(), image, digest); err != nil {
		return err
	}
	s.collectLocked(db, n.Project)
	return nil
}

func (s *Service) ListTags(_ context.Context, r *artifactregistrypb.ListTagsRequest) (*artifactregistrypb.ListTagsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, image, err := s.packageLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT tag, digest FROM ar_tags WHERE repo = ? AND image = ? ORDER BY tag`, n.String(), image)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pkg := n.String() + "/packages/" + packageID(image)
	var names []string
	byName := map[string]*artifactregistrypb.Tag{}
	for rows.Next() {
		var tag, digest string
		rows.Scan(&tag, &digest)
		t := &artifactregistrypb.Tag{Name: pkg + "/tags/" + tag, Version: pkg + "/versions/" + digest}
		names = append(names, t.Name)
		byName[t.Name] = t
	}
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListTagsResponse{NextPageToken: next}
	for _, name := range pg {
		out.Tags = append(out.Tags, byName[name])
	}
	return out, nil
}

func (s *Service) tagParts(name string) (pkgName, tag string, err error) {
	pkgName, tag, ok := strings.Cut(name, "/tags/")
	if !ok || !tagPattern.MatchString(tag) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid tag %q: use PACKAGE_NAME/tags/TAG.", name)
	}
	return pkgName, tag, nil
}

func (s *Service) GetTag(_ context.Context, r *artifactregistrypb.GetTagRequest) (*artifactregistrypb.Tag, error) {
	pkgName, tag, err := s.tagParts(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, image, err := s.packageLocked(pkgName)
	if err != nil {
		return nil, err
	}
	var digest string
	if err := db.QueryRow(`SELECT digest FROM ar_tags WHERE repo = ? AND image = ? AND tag = ?`, n.String(), image, tag).Scan(&digest); err != nil {
		return nil, status.Errorf(codes.NotFound, "Tag %q not found.", r.GetName())
	}
	return &artifactregistrypb.Tag{Name: r.GetName(), Version: pkgName + "/versions/" + digest}, nil
}

// setTagLocked points a tag at a version of the image, if the repository's
// tags may move.
func (s *Service) checkTagLocked(db *sql.DB, n repoName, image, tag, digest string) error {
	_, repo, err := s.repoLocked(n.String())
	if err != nil {
		return err
	}
	var cur string
	db.QueryRow(`SELECT digest FROM ar_tags WHERE repo = ? AND image = ? AND tag = ?`, n.String(), image, tag).Scan(&cur)
	if cur != "" && cur != digest && repo.GetDockerConfig().GetImmutableTags() {
		return status.Errorf(codes.FailedPrecondition, "Tag %s already points at %s, and tags in %s are immutable.", tag, cur, n.ID)
	}
	return nil
}

func (s *Service) setTagLocked(db *sql.DB, n repoName, image, tag, digest string) error {
	if err := s.checkTagLocked(db, n, image, tag, digest); err != nil {
		return err
	}
	return registry.SetTag(db, registry.Repository{Key: n.String(), Image: image}, tag, digest)
}

func (s *Service) CreateTag(_ context.Context, r *artifactregistrypb.CreateTagRequest) (*artifactregistrypb.Tag, error) {
	return s.putTag(r.GetParent()+"/tags/"+r.GetTagId(), r.GetTag().GetVersion(), true)
}

func (s *Service) UpdateTag(_ context.Context, r *artifactregistrypb.UpdateTagRequest) (*artifactregistrypb.Tag, error) {
	return s.putTag(r.GetTag().GetName(), r.GetTag().GetVersion(), false)
}

func (s *Service) putTag(name, version string, create bool) (*artifactregistrypb.Tag, error) {
	pkgName, tag, err := s.tagParts(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, m, err := s.versionLocked(version)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(version, pkgName+"/versions/") {
		return nil, status.Errorf(codes.InvalidArgument, "Version %q isn't in package %q.", version, pkgName)
	}
	var exists int
	db.QueryRow(`SELECT COUNT(*) FROM ar_tags WHERE repo = ? AND image = ? AND tag = ?`, n.String(), m.image, tag).Scan(&exists)
	if create && exists > 0 {
		return nil, status.Errorf(codes.AlreadyExists, "Tag %q already exists.", name)
	}
	if !create && exists == 0 {
		return nil, status.Errorf(codes.NotFound, "Tag %q not found.", name)
	}
	if err := s.setTagLocked(db, n, m.image, tag, m.digest); err != nil {
		return nil, err
	}
	return &artifactregistrypb.Tag{Name: name, Version: version}, nil
}

func (s *Service) DeleteTag(_ context.Context, r *artifactregistrypb.DeleteTagRequest) (*emptypb.Empty, error) {
	pkgName, tag, err := s.tagParts(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, image, err := s.packageLocked(pkgName)
	if err != nil {
		return nil, err
	}
	res, err := db.Exec(`DELETE FROM ar_tags WHERE repo = ? AND image = ? AND tag = ?`, n.String(), image, tag)
	if err != nil {
		return nil, err
	}
	if c, _ := res.RowsAffected(); c == 0 {
		return nil, status.Errorf(codes.NotFound, "Tag %q not found.", r.GetName())
	}
	return &emptypb.Empty{}, nil
}

// ---- Blob garbage collection ----

// collectLocked deletes a project's blobs that no manifest refers to, once
// they're older than blobGrace.
func (s *Service) collectLocked(db *sql.DB, project string) {
	rows, err := db.Query(`SELECT media_type, content FROM ar_manifests`)
	if err != nil {
		return
	}
	used := map[string]bool{}
	for rows.Next() {
		var mt string
		var content []byte
		rows.Scan(&mt, &content)
		if m, _, err := parseManifest(content, mt); err == nil {
			for _, b := range m.blobs() {
				used[b.Digest] = true
			}
		}
	}
	rows.Close()
	cutoff := s.now().Add(-blobGrace).Format(time.RFC3339Nano)
	blobs, err := db.Query(`SELECT digest FROM ar_blobs WHERE created < ?`, cutoff)
	if err != nil {
		return
	}
	var drop []string
	for blobs.Next() {
		var d string
		blobs.Scan(&d)
		if !used[d] {
			drop = append(drop, d)
		}
	}
	blobs.Close()
	for _, d := range drop {
		if err := os.Remove(s.blobPath(project, d)); err == nil || os.IsNotExist(err) {
			db.Exec(`DELETE FROM ar_blobs WHERE digest = ?`, d)
		}
	}
}

// ---- IAM ----

func (s *Service) policyDB(resource string) (*sql.DB, error) {
	db, _, err := s.repoLocked(resource)
	return db, err
}

func (s *Service) GetIamPolicy(_ context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, r.GetResource(), nil)
}

func (s *Service) SetIamPolicy(_ context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.policyDB(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Set(db, r.GetResource(), r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	s.mu.Lock()
	_, err := s.policyDB(r.GetResource())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}

// LocalImage maps an image in one of gcp-local's Docker repositories
// (LOCATION-docker.pkg.dev/PROJECT/REPO/IMAGE[:TAG|@DIGEST]) to the same
// image in the local registry at registryHost. Other references, such as
// Google's public images, are returned unchanged.
func (s *Service) LocalImage(ref, registryHost string) string {
	project, repo, path, ok := parseImageRef(ref)
	if !ok || registryHost == "" {
		return ref
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, repository, _, err := s.findRepo(project, repo)
	if err != nil || repository.Format != artifactregistrypb.Repository_DOCKER {
		return ref
	}
	return registryHost + "/" + path
}

// ---- Console ----

// RepositorySummary describes a repository for the console.
type RepositorySummary struct {
	ID, Location, Format, URI, LocalURI string
	Images                              int
	Size                                int64
}

// Summaries lists a project's repositories. registryHost is where the local
// registry listens, for the push address.
func (s *Service) Summaries(project, registryHost string) []RepositorySummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil
	}
	rows, err := db.Query(`SELECT spec FROM ar_repositories ORDER BY name`)
	if err != nil {
		return nil
	}
	var repos []*artifactregistrypb.Repository
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		repo := &artifactregistrypb.Repository{}
		if protojson.Unmarshal([]byte(spec), repo) == nil {
			repos = append(repos, repo)
		}
	}
	rows.Close()
	var out []RepositorySummary
	for _, repo := range repos {
		n, _ := parseRepo(repo.Name)
		sum := RepositorySummary{ID: n.ID, Location: n.Location, Format: strings.ToLower(repo.Format.String()), URI: repo.RegistryUri,
			Size: withSize(db, repo).SizeBytes}
		if repo.Format == artifactregistrypb.Repository_DOCKER && repo.Mode == artifactregistrypb.Repository_STANDARD_REPOSITORY {
			sum.LocalURI = registryHost + "/" + n.Project + "/" + n.ID
		}
		if repo.Format == artifactregistrypb.Repository_DOCKER {
			db.QueryRow(`SELECT COUNT(DISTINCT image) FROM ar_manifests WHERE repo = ?`, repo.Name).Scan(&sum.Images)
		} else {
			// Other formats count their packages, and have a prefix of their own.
			db.QueryRow(`SELECT COUNT(*) FROM ar_packages WHERE repo = ?`, repo.Name).Scan(&sum.Images)
			sum.LocalURI = nativeURL("http://"+registryHost, strings.ToLower(repo.Format.String()), n)
		}
		out = append(out, sum)
	}
	return out
}

// protojsonUnmarshal reads a stored repository.
func protojsonUnmarshal(spec string, m proto.Message) error {
	return protojson.Unmarshal([]byte(spec), m)
}

// nativeURL is where a tool reaches a repository of a native format on the
// local registry, or "" for formats that have none.
func nativeURL(host, kind string, n repoName) string {
	switch kind {
	case "npm", "maven", "python", "go":
		return host + "/" + kind + "/" + n.Project + "/" + n.ID
	case "yum":
		return host + "/yum/projects/" + n.Project + "/" + n.ID
	case "apt":
		return host + "/apt/projects/" + n.Project + " " + n.ID + " main"
	}
	return ""
}
