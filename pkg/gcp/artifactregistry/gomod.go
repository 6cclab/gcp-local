package artifactregistry

// Go: the GOPROXY protocol (@v/list, .info, .mod, .zip and @latest) for
// modules uploaded through the API's goModules:create. A package is the
// module path and a version is a canonical version like v1.2.3.

import (
	"archive/zip"
	"bytes"
	"database/sql"
	"io"
	"regexp"
	"strings"
	"unicode"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var goVersionPattern = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?(\+incompatible)?$`)

// goUnescape reverses the proxy protocol's case encoding: !x is X.
func goUnescape(s string) (string, bool) {
	var b strings.Builder
	bang := false
	for _, r := range s {
		switch {
		case bang:
			if !unicode.IsLower(r) {
				return "", false
			}
			b.WriteRune(unicode.ToUpper(r))
			bang = false
		case r == '!':
			bang = true
		case unicode.IsUpper(r):
			return "", false
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), !bang
}

func (a *artReq) serveGo() {
	if !a.read() {
		a.plain(405, "Method not allowed")
		return
	}
	mod, tail, ok := strings.Cut(a.rest, "/@v/")
	if !ok {
		if mod, ok = strings.CutSuffix(a.rest, "/@latest"); !ok {
			a.plain(404, "not found: "+a.rest)
			return
		}
		tail = "@latest"
	}
	module, ok := goUnescape(mod)
	if !ok {
		a.plain(404, "not found: invalid module path "+mod)
		return
	}
	byVersion := map[string]goVersion{}
	for _, leaf := range a.leaves() {
		vs, err := listVersionRows(leaf.db, leaf.repo.Name, module)
		if err != nil {
			a.plain(500, err.Error())
			return
		}
		mergeGoVersions(byVersion, leaf, vs)
	}
	if len(byVersion) == 0 {
		a.plain(404, "not found: module "+module+": no versions in repository "+a.n.ID)
		return
	}
	var names []string
	for version := range byVersion {
		names = append(names, version)
	}
	names = sortedVersions(names)
	info := func(v versionRow) any {
		return map[string]string{"Version": v.Version, "Time": v.Created.UTC().Format("2006-01-02T15:04:05Z")}
	}
	switch {
	case tail == "list":
		a.bytes("text/plain; charset=utf-8", []byte(strings.Join(names, "\n")+"\n"))
	case tail == "@latest":
		latest := names[len(names)-1]
		for i := len(names) - 1; i >= 0; i-- {
			if !strings.Contains(names[i], "-") {
				latest = names[i]
				break
			}
		}
		a.json(200, info(byVersion[latest].row))
	default:
		dot := strings.LastIndex(tail, ".")
		if dot < 0 {
			a.plain(404, "not found: "+tail)
			return
		}
		version, ext := tail[:dot], tail[dot+1:]
		v, ok := byVersion[version]
		if !ok {
			a.plain(404, "not found: "+module+"@"+version+": invalid version: unknown revision "+version)
			return
		}
		if ext == "info" {
			a.json(200, info(v.row))
			return
		}
		f, ok := loadFile(v.leaf.db, v.leaf.repo.Name, module, version, version+"."+ext)
		if !ok {
			a.plain(404, "not found: "+module+"@"+version+"."+ext)
			return
		}
		ctype := "text/plain; charset=utf-8"
		if ext == "zip" {
			ctype = "application/zip"
		}
		a.bytes(ctype, f.Content)
	}
}

type goVersion struct {
	row  versionRow
	leaf *artReq
}

func mergeGoVersions(out map[string]goVersion, leaf *artReq, rows []versionRow) {
	for _, row := range rows {
		if _, exists := out[row.Version]; !exists {
			out[row.Version] = goVersion{row, leaf}
		}
	}
}

// uploadGo takes a module's zip, as `gcloud artifacts go upload` sends it.
// The module path and version come with the upload.
func (s *Service) uploadGo(db *sql.DB, repo *artifactregistrypb.Repository, n repoName, data []byte, meta map[string]string) (proto.Message, error) {
	module := firstOf(meta, "modulePath", "module_path", "module", "name")
	version := meta["version"]
	if module == "" || !goVersionPattern.MatchString(version) {
		return nil, status.Error(codes.InvalidArgument, "A Go module upload needs modulePath and a canonical version like v1.2.3.")
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "The module isn't a zip file.")
	}
	prefix := module + "@" + version + "/"
	mod := []byte("module " + module + "\n")
	for _, f := range zr.File {
		if !strings.HasPrefix(f.Name, prefix) {
			return nil, status.Errorf(codes.InvalidArgument, "%s should be inside %s, as in a Go module zip.", f.Name, prefix)
		}
		if f.Name == prefix+"go.mod" {
			rc, err := f.Open()
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, "go.mod can't be read from the zip.")
			}
			mod, _ = io.ReadAll(rc)
			rc.Close()
		}
	}
	if _, ok := getVersionRow(db, repo.Name, module, version); ok {
		return nil, status.Errorf(codes.AlreadyExists, "Module %s@%s already exists in %s.", module, version, n.ID)
	}
	if _, err := s.putFileLocked(db, repo.Name, module, version, version+".zip", data, false); err != nil {
		return nil, err
	}
	if _, err := s.putFileLocked(db, repo.Name, module, version, version+".mod", mod, false); err != nil {
		return nil, err
	}
	v, _ := getVersionRow(db, repo.Name, module, version)
	return &artifactregistrypb.GoModule{Name: n.String() + "/goModules/" + packageID(module) + ":" + version, Version: version,
		CreateTime: timestamppb.New(v.Created), UpdateTime: timestamppb.New(v.Updated)}, nil
}

func firstOf(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if m[k] != "" {
			return m[k]
		}
	}
	return ""
}
