package artifactregistry

// The API's packages, versions, files and tags for repositories that aren't
// Docker. Docker repositories keep their images in the registry's manifest
// tables (service.go); every other format keeps them in the generic store
// (store.go), and the methods here answer for those.

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

// api is the service as gRPC and REST see it: each method answers for
// non-Docker repositories itself and hands Docker ones to the Service.
type api struct{ *Service }

// generic reports whether name, a repository or something in one, is in a
// repository that isn't Docker.
func (s *Service) generic(name string) bool {
	n, err := parseRepo(name)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, repo, err := s.repoLocked(n.String())
	return err == nil && repo.Format != artifactregistrypb.Repository_DOCKER
}

// ---- Names ----

func pkgResource(n repoName, pkg string) string { return n.String() + "/packages/" + packageID(pkg) }

func versionResource(n repoName, pkg, version string) string {
	return pkgResource(n, pkg) + "/versions/" + version
}

func parsePackage(name string) (repoName, string, error) {
	n, id, err := splitUnder(name, "packages")
	if err != nil {
		return n, "", err
	}
	pkg, err := url.PathUnescape(id)
	if err != nil || pkg == "" || strings.Contains(id, "/") {
		return n, "", status.Errorf(codes.InvalidArgument, "Invalid package %q: use REPOSITORY_NAME/packages/PACKAGE, with / in the package escaped as %%2F.", name)
	}
	return n, pkg, nil
}

func parseVersion(name string) (repoName, string, string, error) {
	n, tail, err := splitUnder(name, "packages")
	if err != nil {
		return n, "", "", err
	}
	parts := strings.Split(tail, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] != "versions" || parts[2] == "" {
		return n, "", "", status.Errorf(codes.InvalidArgument, "Invalid version %q: use PACKAGE_NAME/versions/VERSION.", name)
	}
	n, pkg, err := parsePackage(n.String() + "/packages/" + parts[0])
	return n, pkg, parts[2], err
}

func parseTag(name string) (repoName, string, string, error) {
	n, tail, err := splitUnder(name, "packages")
	if err != nil {
		return n, "", "", err
	}
	parts := strings.Split(tail, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] != "tags" || !kfpTagID.MatchString(parts[2]) {
		return n, "", "", status.Errorf(codes.InvalidArgument, "Invalid tag %q: use PACKAGE_NAME/tags/TAG.", name)
	}
	n, pkg, err := parsePackage(n.String() + "/packages/" + parts[0])
	return n, pkg, parts[2], err
}

// fileID is the name Artifact Registry gives a file: PACKAGE:VERSION:NAME,
// or the path for Maven, with / escaped as %2F.
func filePlain(format artifactregistrypb.Repository_Format, f fileRow) string {
	if format == artifactregistrypb.Repository_MAVEN {
		return f.Name
	}
	return f.Pkg + ":" + f.Version + ":" + f.Name
}

func fileResource(n repoName, format artifactregistrypb.Repository_Format, f fileRow) string {
	return n.String() + "/files/" + strings.ReplaceAll(filePlain(format, f), "/", "%2F")
}

func annotationsOf(s string) map[string]string {
	m := map[string]string{}
	json.Unmarshal([]byte(s), &m)
	if len(m) == 0 {
		return nil
	}
	return m
}

func annotationsJSON(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// filterValue reads field = "value" out of an API filter. Only equality
// is supported, which is what the gcloud commands send.
func filterValue(filter, field string) string {
	re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(field) + `\s*=\s*"([^"]*)"`)
	if m := re.FindStringSubmatch(filter); m != nil {
		return m[1]
	}
	return ""
}

// ---- Packages ----

func packageProto(n repoName, p packageRow) *artifactregistrypb.Package {
	return &artifactregistrypb.Package{Name: pkgResource(n, p.Name), DisplayName: p.Name,
		CreateTime: timestamppb.New(p.Created), UpdateTime: timestamppb.New(p.Updated), Annotations: annotationsOf(p.Annotations)}
}

func (a api) ListPackages(ctx context.Context, r *artifactregistrypb.ListPackagesRequest) (*artifactregistrypb.ListPackagesResponse, error) {
	if !a.generic(r.GetParent()) {
		return a.Service.ListPackages(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, repo, err := a.repoLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	n, _ := parseRepo(repo.Name)
	rows, err := listPackageRows(db, repo.Name)
	if err != nil {
		return nil, err
	}
	byName := map[string]packageRow{}
	var names []string
	for _, p := range rows {
		byName[p.Name] = p
		names = append(names, p.Name)
	}
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListPackagesResponse{NextPageToken: next}
	for _, name := range pg {
		out.Packages = append(out.Packages, packageProto(n, byName[name]))
	}
	return out, nil
}

func (a api) packageLocked(name string) (*sql.DB, repoName, packageRow, error) {
	n, pkg, err := parsePackage(name)
	if err != nil {
		return nil, n, packageRow{}, err
	}
	db, _, err := a.repoLocked(n.String())
	if err != nil {
		return nil, n, packageRow{}, err
	}
	p, ok := getPackageRow(db, n.String(), pkg)
	if !ok {
		return nil, n, p, status.Errorf(codes.NotFound, "Package %q not found.", name)
	}
	return db, n, p, nil
}

func (a api) GetPackage(ctx context.Context, r *artifactregistrypb.GetPackageRequest) (*artifactregistrypb.Package, error) {
	if !a.generic(r.GetName()) {
		return a.Service.GetPackage(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, n, p, err := a.packageLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	return packageProto(n, p), nil
}

func (a api) UpdatePackage(ctx context.Context, r *artifactregistrypb.UpdatePackageRequest) (*artifactregistrypb.Package, error) {
	if !a.generic(r.GetPackage().GetName()) {
		return a.Service.UpdatePackage(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, n, p, err := a.packageLocked(r.GetPackage().GetName())
	if err != nil {
		return nil, err
	}
	cur := packageProto(n, p)
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"annotations"}
	}
	if err := rest.ApplyMask(cur, r.GetPackage(), paths, "name", "display_name", "create_time", "update_time"); err != nil {
		return nil, err
	}
	now := tstr(a.now())
	if _, err := db.Exec(`UPDATE ar_packages SET annotations = ?, update_time = ? WHERE repo = ? AND name = ?`, annotationsJSON(cur.Annotations), now, n.String(), p.Name); err != nil {
		return nil, err
	}
	p.Annotations, p.Updated = annotationsJSON(cur.Annotations), ptime(now)
	return packageProto(n, p), nil
}

func (a api) DeletePackage(ctx context.Context, r *artifactregistrypb.DeletePackageRequest) (*longrunningpb.Operation, error) {
	if !a.generic(r.GetName()) {
		return a.Service.DeletePackage(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, n, p, err := a.packageLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	if err := deletePackageRows(db, n.String(), p.Name); err != nil {
		return nil, err
	}
	return a.operationLocked(db, n.Project, n.Location, &emptypb.Empty{})
}

// ---- Versions ----

func versionProto(n repoName, v versionRow, tags map[string]string, full bool) *artifactregistrypb.Version {
	out := &artifactregistrypb.Version{Name: versionResource(n, v.Pkg, v.Version), Description: v.Description,
		CreateTime: timestamppb.New(v.Created), UpdateTime: timestamppb.New(v.Updated), Annotations: annotationsOf(v.Annotations)}
	if v.Metadata != "" {
		var m map[string]any
		if json.Unmarshal([]byte(v.Metadata), &m) == nil {
			out.Metadata, _ = structpb.NewStruct(m)
		}
	}
	if full {
		var names []string
		for t, ver := range tags {
			if ver == v.Version {
				names = append(names, t)
			}
		}
		sort.Strings(names)
		for _, t := range names {
			out.RelatedTags = append(out.RelatedTags, &artifactregistrypb.Tag{Name: pkgResource(n, v.Pkg) + "/tags/" + t, Version: out.Name})
		}
	}
	return out
}

func (a api) ListVersions(ctx context.Context, r *artifactregistrypb.ListVersionsRequest) (*artifactregistrypb.ListVersionsResponse, error) {
	if !a.generic(r.GetParent()) {
		return a.Service.ListVersions(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, n, p, err := a.packageLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	rows, err := listVersionRows(db, n.String(), p.Name)
	if err != nil {
		return nil, err
	}
	byName := map[string]versionRow{}
	var names []string
	for _, v := range rows {
		byName[v.Version] = v
		names = append(names, v.Version)
	}
	tags := packageTags(db, n.String(), p.Name)
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListVersionsResponse{NextPageToken: next}
	for _, name := range pg {
		out.Versions = append(out.Versions, versionProto(n, byName[name], tags, r.GetView() == artifactregistrypb.VersionView_FULL))
	}
	return out, nil
}

func (a api) versionLocked(name string) (*sql.DB, repoName, versionRow, error) {
	n, pkg, version, err := parseVersion(name)
	if err != nil {
		return nil, n, versionRow{}, err
	}
	db, _, err := a.repoLocked(n.String())
	if err != nil {
		return nil, n, versionRow{}, err
	}
	v, ok := getVersionRow(db, n.String(), pkg, version)
	if !ok {
		return nil, n, v, status.Errorf(codes.NotFound, "Version %q not found.", name)
	}
	return db, n, v, nil
}

func (a api) GetVersion(ctx context.Context, r *artifactregistrypb.GetVersionRequest) (*artifactregistrypb.Version, error) {
	if !a.generic(r.GetName()) {
		return a.Service.GetVersion(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, n, v, err := a.versionLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	return versionProto(n, v, packageTags(db, n.String(), v.Pkg), r.GetView() == artifactregistrypb.VersionView_FULL), nil
}

func (a api) UpdateVersion(ctx context.Context, r *artifactregistrypb.UpdateVersionRequest) (*artifactregistrypb.Version, error) {
	if !a.generic(r.GetVersion().GetName()) {
		return a.Service.UpdateVersion(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, n, v, err := a.versionLocked(r.GetVersion().GetName())
	if err != nil {
		return nil, err
	}
	tags := packageTags(db, n.String(), v.Pkg)
	cur := versionProto(n, v, tags, false)
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"description", "annotations"}
	}
	if err := rest.ApplyMask(cur, r.GetVersion(), paths, "name", "create_time", "update_time", "related_tags", "metadata", "fingerprints"); err != nil {
		return nil, err
	}
	now := tstr(a.now())
	if _, err := db.Exec(`UPDATE ar_versions SET description = ?, annotations = ?, update_time = ? WHERE repo = ? AND package = ? AND version = ?`,
		cur.Description, annotationsJSON(cur.Annotations), now, n.String(), v.Pkg, v.Version); err != nil {
		return nil, err
	}
	v.Description, v.Annotations, v.Updated = cur.Description, annotationsJSON(cur.Annotations), ptime(now)
	return versionProto(n, v, tags, false), nil
}

func (a api) DeleteVersion(ctx context.Context, r *artifactregistrypb.DeleteVersionRequest) (*longrunningpb.Operation, error) {
	if !a.generic(r.GetName()) {
		return a.Service.DeleteVersion(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, n, v, err := a.versionLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	var tagged []string
	for t, ver := range packageTags(db, n.String(), v.Pkg) {
		if ver == v.Version {
			tagged = append(tagged, t)
		}
	}
	sort.Strings(tagged)
	if len(tagged) > 0 && !r.GetForce() {
		return nil, status.Errorf(codes.FailedPrecondition, "Version %s is tagged %s: delete its tags first, or set force.", v.Version, strings.Join(tagged, ", "))
	}
	if err := deleteVersionRows(db, n.String(), v.Pkg, v.Version); err != nil {
		return nil, err
	}
	return a.operationLocked(db, n.Project, n.Location, &emptypb.Empty{})
}

// BatchDeleteVersions deletes versions of one package, tagged or not.
func (a api) BatchDeleteVersions(_ context.Context, r *artifactregistrypb.BatchDeleteVersionsRequest) (*longrunningpb.Operation, error) {
	n, err := parseRepo(r.GetParent())
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, repo, err := a.repoLocked(n.String())
	if err != nil {
		return nil, err
	}
	docker := repo.Format == artifactregistrypb.Repository_DOCKER
	type target struct {
		pkg, version string
		m            storedManifest
	}
	var targets []target
	for _, name := range r.GetNames() {
		if !strings.HasPrefix(name, n.String()+"/") {
			return nil, status.Errorf(codes.InvalidArgument, "Version %q isn't in %s.", name, n.String())
		}
		if docker {
			_, _, m, err := a.Service.versionLocked(name)
			if err != nil {
				return nil, err
			}
			targets = append(targets, target{m: m})
			continue
		}
		_, _, v, err := a.versionLocked(name)
		if err != nil {
			return nil, err
		}
		targets = append(targets, target{pkg: v.Pkg, version: v.Version})
	}
	if !r.GetValidateOnly() {
		for _, t := range targets {
			if docker {
				err = a.deleteManifestLocked(db, n, t.m.image, t.m.digest)
			} else {
				err = deleteVersionRows(db, n.String(), t.pkg, t.version)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	return a.operationLocked(db, n.Project, n.Location, &emptypb.Empty{})
}

// ---- Files ----

func fileProto(n repoName, format artifactregistrypb.Repository_Format, f fileRow) *artifactregistrypb.File {
	sum := make([]byte, 32)
	for i := range sum {
		sum[i] = hexByte(f.SHA256[2*i : 2*i+2])
	}
	out := &artifactregistrypb.File{
		Name: fileResource(n, format, f), SizeBytes: f.Size,
		Hashes:     []*artifactregistrypb.Hash{{Type: artifactregistrypb.Hash_SHA256, Value: sum}},
		CreateTime: timestamppb.New(f.Created), UpdateTime: timestamppb.New(f.Updated),
		Owner: versionResource(n, f.Pkg, f.Version), Annotations: annotationsOf(f.Annotations),
	}
	if !f.Fetched.IsZero() {
		out.FetchTime = timestamppb.New(f.Fetched)
	}
	return out
}

func hexByte(s string) byte {
	var b byte
	for _, c := range s {
		b <<= 4
		switch {
		case c >= '0' && c <= '9':
			b |= byte(c - '0')
		case c >= 'a' && c <= 'f':
			b |= byte(c-'a') + 10
		}
	}
	return b
}

func (a api) ListFiles(ctx context.Context, r *artifactregistrypb.ListFilesRequest) (*artifactregistrypb.ListFilesResponse, error) {
	if !a.generic(r.GetParent()) {
		return a.Service.ListFiles(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, repo, err := a.repoLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	n, _ := parseRepo(repo.Name)
	all, err := listFiles(db, repo.Name, "", "")
	if err != nil {
		return nil, err
	}
	owner := filterValue(r.GetFilter(), "owner")
	prefix := strings.TrimSuffix(filterValue(r.GetFilter(), "name"), "*")
	byName := map[string]fileRow{}
	var names []string
	for _, f := range all {
		res := fileResource(n, repo.Format, f)
		if owner != "" && !(versionResource(n, f.Pkg, f.Version) == owner || pkgResource(n, f.Pkg) == owner) {
			continue
		}
		if prefix != "" && !strings.HasPrefix(res, prefix) {
			continue
		}
		byName[res] = f
		names = append(names, res)
	}
	sort.Strings(names)
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListFilesResponse{NextPageToken: next}
	for _, name := range pg {
		out.Files = append(out.Files, fileProto(n, repo.Format, byName[name]))
	}
	return out, nil
}

func (a api) fileLocked(name string) (*sql.DB, repoName, artifactregistrypb.Repository_Format, fileRow, error) {
	n, id, err := splitUnder(name, "files")
	if err != nil {
		return nil, n, 0, fileRow{}, err
	}
	want, err := url.PathUnescape(id)
	if err != nil {
		return nil, n, 0, fileRow{}, status.Errorf(codes.InvalidArgument, "Invalid file %q.", name)
	}
	db, repo, err := a.repoLocked(n.String())
	if err != nil {
		return nil, n, 0, fileRow{}, err
	}
	all, err := listFiles(db, repo.Name, "", "")
	if err != nil {
		return nil, n, 0, fileRow{}, err
	}
	for _, f := range all {
		if filePlain(repo.Format, f) == want {
			return db, n, repo.Format, f, nil
		}
	}
	return nil, n, 0, fileRow{}, status.Errorf(codes.NotFound, "File %q not found.", name)
}

func (a api) GetFile(ctx context.Context, r *artifactregistrypb.GetFileRequest) (*artifactregistrypb.File, error) {
	if !a.generic(r.GetName()) {
		return a.Service.GetFile(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, n, format, f, err := a.fileLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	return fileProto(n, format, f), nil
}

func (a api) UpdateFile(ctx context.Context, r *artifactregistrypb.UpdateFileRequest) (*artifactregistrypb.File, error) {
	if !a.generic(r.GetFile().GetName()) {
		return a.Service.UpdateFile(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, n, format, f, err := a.fileLocked(r.GetFile().GetName())
	if err != nil {
		return nil, err
	}
	cur := fileProto(n, format, f)
	paths := r.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"annotations"}
	}
	if err := rest.ApplyMask(cur, r.GetFile(), paths, "name", "size_bytes", "hashes", "create_time", "update_time", "owner", "fetch_time"); err != nil {
		return nil, err
	}
	if _, err := db.Exec(`UPDATE ar_files SET annotations = ? WHERE repo = ? AND package = ? AND version = ? AND name = ?`,
		annotationsJSON(cur.Annotations), n.String(), f.Pkg, f.Version, f.Name); err != nil {
		return nil, err
	}
	return cur, nil
}

func (a api) DeleteFile(ctx context.Context, r *artifactregistrypb.DeleteFileRequest) (*longrunningpb.Operation, error) {
	if !a.generic(r.GetName()) {
		return a.Service.DeleteFile(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, n, _, f, err := a.fileLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	if err := deleteFileRow(db, n.String(), f); err != nil {
		return nil, err
	}
	return a.operationLocked(db, n.Project, n.Location, &emptypb.Empty{})
}

// ---- Tags ----

func (a api) ListTags(ctx context.Context, r *artifactregistrypb.ListTagsRequest) (*artifactregistrypb.ListTagsResponse, error) {
	if !a.generic(r.GetParent()) {
		return a.Service.ListTags(ctx, r)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, n, p, err := a.packageLocked(r.GetParent())
	if err != nil {
		return nil, err
	}
	only := filterValue(r.GetFilter(), "version")
	var names []string
	byName := map[string]*artifactregistrypb.Tag{}
	for tag, version := range packageTags(db, n.String(), p.Name) {
		t := &artifactregistrypb.Tag{Name: pkgResource(n, p.Name) + "/tags/" + tag, Version: versionResource(n, p.Name, version)}
		if only != "" && t.Version != only {
			continue
		}
		names = append(names, t.Name)
		byName[t.Name] = t
	}
	sort.Strings(names)
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListTagsResponse{NextPageToken: next}
	for _, name := range pg {
		out.Tags = append(out.Tags, byName[name])
	}
	return out, nil
}

func (a api) GetTag(ctx context.Context, r *artifactregistrypb.GetTagRequest) (*artifactregistrypb.Tag, error) {
	if !a.generic(r.GetName()) {
		return a.Service.GetTag(ctx, r)
	}
	n, pkg, tag, err := parseTag(r.GetName())
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, _, err := a.repoLocked(n.String())
	if err != nil {
		return nil, err
	}
	version, ok := packageTags(db, n.String(), pkg)[tag]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Tag %q not found.", r.GetName())
	}
	return &artifactregistrypb.Tag{Name: r.GetName(), Version: versionResource(n, pkg, version)}, nil
}

func (a api) putTag(name, versionName string, create bool) (*artifactregistrypb.Tag, error) {
	n, pkg, tag, err := parseTag(name)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, _, v, err := a.versionLocked(versionName)
	if err != nil {
		return nil, err
	}
	if v.Pkg != pkg {
		return nil, status.Errorf(codes.InvalidArgument, "Version %q isn't in package %q.", versionName, pkgResource(n, pkg))
	}
	_, exists := packageTags(db, n.String(), pkg)[tag]
	if create && exists {
		return nil, status.Errorf(codes.AlreadyExists, "Tag %q already exists.", name)
	}
	if !create && !exists {
		return nil, status.Errorf(codes.NotFound, "Tag %q not found.", name)
	}
	if err := setPackageTag(db, n.String(), pkg, tag, v.Version); err != nil {
		return nil, err
	}
	return &artifactregistrypb.Tag{Name: name, Version: versionName}, nil
}

func (a api) CreateTag(ctx context.Context, r *artifactregistrypb.CreateTagRequest) (*artifactregistrypb.Tag, error) {
	if !a.generic(r.GetParent()) {
		return a.Service.CreateTag(ctx, r)
	}
	return a.putTag(r.GetParent()+"/tags/"+r.GetTagId(), r.GetTag().GetVersion(), true)
}

func (a api) UpdateTag(ctx context.Context, r *artifactregistrypb.UpdateTagRequest) (*artifactregistrypb.Tag, error) {
	if !a.generic(r.GetTag().GetName()) {
		return a.Service.UpdateTag(ctx, r)
	}
	return a.putTag(r.GetTag().GetName(), r.GetTag().GetVersion(), false)
}

func (a api) DeleteTag(ctx context.Context, r *artifactregistrypb.DeleteTagRequest) (*emptypb.Empty, error) {
	if !a.generic(r.GetName()) {
		return a.Service.DeleteTag(ctx, r)
	}
	n, pkg, tag, err := parseTag(r.GetName())
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	db, _, err := a.repoLocked(n.String())
	if err != nil {
		return nil, err
	}
	ok, err := deletePackageTag(db, n.String(), pkg, tag)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Tag %q not found.", r.GetName())
	}
	return &emptypb.Empty{}, nil
}

// ---- Format views: Maven artifacts, npm and Python packages ----

// formatRows lists a repository's versions with their files, for the
// per-format listings.
func (a api) formatRows(parent string, want artifactregistrypb.Repository_Format) (repoName, []versionRow, map[string]map[string]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	db, repo, err := a.repoLocked(parent)
	if err != nil {
		return repoName{}, nil, nil, err
	}
	n, _ := parseRepo(repo.Name)
	if repo.Format != want {
		return n, nil, nil, status.Errorf(codes.FailedPrecondition, "Repository %s is a %s repository, not %s.", n.ID, repo.Format, want)
	}
	vs, err := listVersionRows(db, repo.Name, "")
	if err != nil {
		return n, nil, nil, err
	}
	tags := map[string]map[string]string{}
	for _, v := range vs {
		if _, ok := tags[v.Pkg]; !ok {
			tags[v.Pkg] = packageTags(db, repo.Name, v.Pkg)
		}
	}
	return n, vs, tags, nil
}

func (a api) versionID(vs []versionRow, name, sep string) (versionRow, error) {
	id, err := url.PathUnescape(name)
	if err != nil {
		return versionRow{}, status.Errorf(codes.InvalidArgument, "Invalid name %q.", name)
	}
	for _, v := range vs {
		if v.Pkg+sep+v.Version == id {
			return v, nil
		}
	}
	return versionRow{}, status.Errorf(codes.NotFound, "%q not found.", name)
}

func tagsFor(tags map[string]string, version string) []string {
	var out []string
	for t, v := range tags {
		if v == version {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func npmProto(n repoName, v versionRow, tags map[string]string) *artifactregistrypb.NpmPackage {
	return &artifactregistrypb.NpmPackage{Name: n.String() + "/npmPackages/" + packageID(v.Pkg) + ":" + v.Version, PackageName: v.Pkg, Version: v.Version,
		Tags: tagsFor(tags, v.Version), CreateTime: timestamppb.New(v.Created), UpdateTime: timestamppb.New(v.Updated)}
}

func (a api) ListNpmPackages(_ context.Context, r *artifactregistrypb.ListNpmPackagesRequest) (*artifactregistrypb.ListNpmPackagesResponse, error) {
	n, vs, tags, err := a.formatRows(r.GetParent(), artifactregistrypb.Repository_NPM)
	if err != nil {
		return nil, err
	}
	byName := map[string]*artifactregistrypb.NpmPackage{}
	var names []string
	for _, v := range vs {
		p := npmProto(n, v, tags[v.Pkg])
		byName[p.Name] = p
		names = append(names, p.Name)
	}
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListNpmPackagesResponse{NextPageToken: next}
	for _, name := range pg {
		out.NpmPackages = append(out.NpmPackages, byName[name])
	}
	return out, nil
}

func (a api) GetNpmPackage(_ context.Context, r *artifactregistrypb.GetNpmPackageRequest) (*artifactregistrypb.NpmPackage, error) {
	n, id, err := splitUnder(r.GetName(), "npmPackages")
	if err != nil {
		return nil, err
	}
	_, vs, tags, err := a.formatRows(n.String(), artifactregistrypb.Repository_NPM)
	if err != nil {
		return nil, err
	}
	v, err := a.versionID(vs, id, ":")
	if err != nil {
		return nil, err
	}
	return npmProto(n, v, tags[v.Pkg]), nil
}

func (a api) pythonProto(n repoName, v versionRow) *artifactregistrypb.PythonPackage {
	return &artifactregistrypb.PythonPackage{Name: n.String() + "/pythonPackages/" + packageID(v.Pkg) + ":" + v.Version, PackageName: v.Pkg, Version: v.Version,
		Uri:        n.Location + "-python.pkg.dev/" + n.Project + "/" + n.ID + "/simple/" + v.Pkg + "/",
		CreateTime: timestamppb.New(v.Created), UpdateTime: timestamppb.New(v.Updated)}
}

func (a api) ListPythonPackages(_ context.Context, r *artifactregistrypb.ListPythonPackagesRequest) (*artifactregistrypb.ListPythonPackagesResponse, error) {
	n, vs, _, err := a.formatRows(r.GetParent(), artifactregistrypb.Repository_PYTHON)
	if err != nil {
		return nil, err
	}
	byName := map[string]*artifactregistrypb.PythonPackage{}
	var names []string
	for _, v := range vs {
		p := a.pythonProto(n, v)
		byName[p.Name] = p
		names = append(names, p.Name)
	}
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListPythonPackagesResponse{NextPageToken: next}
	for _, name := range pg {
		out.PythonPackages = append(out.PythonPackages, byName[name])
	}
	return out, nil
}

func (a api) GetPythonPackage(_ context.Context, r *artifactregistrypb.GetPythonPackageRequest) (*artifactregistrypb.PythonPackage, error) {
	n, id, err := splitUnder(r.GetName(), "pythonPackages")
	if err != nil {
		return nil, err
	}
	_, vs, _, err := a.formatRows(n.String(), artifactregistrypb.Repository_PYTHON)
	if err != nil {
		return nil, err
	}
	v, err := a.versionID(vs, id, ":")
	if err != nil {
		return nil, err
	}
	return a.pythonProto(n, v), nil
}

func mavenProto(n repoName, v versionRow) *artifactregistrypb.MavenArtifact {
	group, artifact, _ := strings.Cut(v.Pkg, ":")
	path := strings.ReplaceAll(group, ".", "/") + "/" + artifact + "/" + v.Version + "/" + artifact + "-" + v.Version + ".pom"
	return &artifactregistrypb.MavenArtifact{Name: n.String() + "/mavenArtifacts/" + v.Pkg + ":" + v.Version,
		PomUri:  n.Location + "-maven.pkg.dev/" + n.Project + "/" + n.ID + "/" + path,
		GroupId: group, ArtifactId: artifact, Version: v.Version,
		CreateTime: timestamppb.New(v.Created), UpdateTime: timestamppb.New(v.Updated)}
}

func (a api) ListMavenArtifacts(_ context.Context, r *artifactregistrypb.ListMavenArtifactsRequest) (*artifactregistrypb.ListMavenArtifactsResponse, error) {
	n, vs, _, err := a.formatRows(r.GetParent(), artifactregistrypb.Repository_MAVEN)
	if err != nil {
		return nil, err
	}
	byName := map[string]*artifactregistrypb.MavenArtifact{}
	var names []string
	for _, v := range vs {
		m := mavenProto(n, v)
		byName[m.Name] = m
		names = append(names, m.Name)
	}
	pg, next := page(names, r.GetPageSize(), r.GetPageToken())
	out := &artifactregistrypb.ListMavenArtifactsResponse{NextPageToken: next}
	for _, name := range pg {
		out.MavenArtifacts = append(out.MavenArtifacts, byName[name])
	}
	return out, nil
}

func (a api) GetMavenArtifact(_ context.Context, r *artifactregistrypb.GetMavenArtifactRequest) (*artifactregistrypb.MavenArtifact, error) {
	n, id, err := splitUnder(r.GetName(), "mavenArtifacts")
	if err != nil {
		return nil, err
	}
	_, vs, _, err := a.formatRows(n.String(), artifactregistrypb.Repository_MAVEN)
	if err != nil {
		return nil, err
	}
	v, err := a.versionID(vs, id, ":")
	if err != nil {
		return nil, err
	}
	return mavenProto(n, v), nil
}
