package artifactregistry

// apt: a Debian repository whose distribution is the repository's ID and
// whose one component is main, the way Artifact Registry lays it out:
//
//	deb [trusted=yes] http://localhost:PORT/apt/projects/PROJECT REPOSITORY main
//
// Packages come in through the API's aptArtifacts:create upload. Release and
// the Packages indexes are built from the stored packages on each request.
// gcp-local doesn't sign them; mark the source trusted=yes.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"github.com/klauspost/compress/zstd"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// debControl reads the control file out of a .deb: an ar archive whose
// control.tar member (gzip, zstd or plain) holds ./control. A .deb whose
// control archive is xz can't be read here; the caller falls back to the
// file name.
func debControl(deb []byte) (string, error) {
	const magic = "!<arch>\n"
	if !bytes.HasPrefix(deb, []byte(magic)) {
		return "", fmt.Errorf("not an ar archive")
	}
	rest := deb[len(magic):]
	for len(rest) >= 60 {
		name := strings.TrimRight(strings.TrimSpace(string(rest[:16])), "/")
		var size int
		fmt.Sscanf(strings.TrimSpace(string(rest[48:58])), "%d", &size)
		body := rest[60:]
		if size > len(body) {
			return "", fmt.Errorf("truncated archive")
		}
		body, rest = body[:size], body[size:]
		if size%2 == 1 && len(rest) > 0 {
			rest = rest[1:]
		}
		if !strings.HasPrefix(name, "control.tar") {
			continue
		}
		var r io.Reader = bytes.NewReader(body)
		switch strings.TrimPrefix(name, "control.tar") {
		case "":
		case ".gz":
			gz, err := gzip.NewReader(r)
			if err != nil {
				return "", err
			}
			r = gz
		case ".zst":
			zr, err := zstd.NewReader(r)
			if err != nil {
				return "", err
			}
			defer zr.Close()
			r = zr
		default:
			return "", fmt.Errorf("control archive %s isn't gzip or zstd", name)
		}
		tr := tar.NewReader(r)
		for {
			h, err := tr.Next()
			if err != nil {
				return "", fmt.Errorf("no control file")
			}
			if path.Clean(h.Name) == "control" {
				b, err := io.ReadAll(tr)
				return string(b), err
			}
		}
	}
	return "", fmt.Errorf("no control archive")
}

// controlFields reads a control paragraph's fields, keeping continuation
// lines with their field.
func controlFields(control string) map[string]string {
	out := map[string]string{}
	key := ""
	for _, line := range strings.Split(control, "\n") {
		switch {
		case line == "":
		case line[0] == ' ' || line[0] == '\t':
			if key != "" {
				out[key] += "\n" + line
			}
		default:
			k, v, ok := strings.Cut(line, ":")
			if ok {
				key = k
				out[k] = strings.TrimSpace(v)
			}
		}
	}
	return out
}

// debFileName is how a package is named in the pool: NAME_VERSION_ARCH.deb,
// with an epoch's colon escaped.
func debFileName(pkg, version, arch string) string {
	return pkg + "_" + strings.ReplaceAll(version, ":", "%3a") + "_" + arch + ".deb"
}

func (s *Service) uploadApt(db *sql.DB, repo *artifactregistrypb.Repository, n repoName, data []byte, filename string) (proto.Message, error) {
	if len(data) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The upload is empty: send the .deb as the request body.")
	}
	control, err := debControl(data)
	fields := controlFields(control)
	if err != nil || fields["Package"] == "" {
		// Without a readable control file, the file name says what it is.
		parts := strings.Split(strings.TrimSuffix(path.Base(filename), ".deb"), "_")
		if len(parts) != 3 || !strings.HasSuffix(filename, ".deb") {
			return nil, status.Errorf(codes.InvalidArgument, "Can't read the package's control file (%v), and its file name isn't NAME_VERSION_ARCH.deb.", err)
		}
		fields = map[string]string{"Package": parts[0], "Version": strings.ReplaceAll(parts[1], "%3a", ":"), "Architecture": parts[2],
			"Maintainer": "unknown <unknown@localhost>", "Description": parts[0]}
		control = "Package: " + fields["Package"] + "\nVersion: " + fields["Version"] + "\nArchitecture: " + fields["Architecture"] +
			"\nMaintainer: " + fields["Maintainer"] + "\nDescription: " + fields["Description"] + "\n"
	}
	pkg, version, arch := fields["Package"], fields["Version"], fields["Architecture"]
	if fields["Version"] == "" || arch == "" {
		return nil, status.Error(codes.InvalidArgument, "The control file needs Package, Version and Architecture.")
	}
	name := debFileName(pkg, version, arch)
	if _, ok := loadFile(db, repo.Name, pkg, version, name); ok {
		return nil, status.Errorf(codes.AlreadyExists, "%s already exists in %s.", name, n.ID)
	}
	if _, err := s.putFileLocked(db, repo.Name, pkg, version, name, data, false); err != nil {
		return nil, err
	}
	setFileMeta(db, repo.Name, fileRow{Pkg: pkg, Version: version, Name: name}, strings.TrimRight(control, "\n"))
	return &artifactregistrypb.ImportAptArtifactsResponse{AptArtifacts: []*artifactregistrypb.AptArtifact{{
		Name:        n.String() + "/aptArtifacts/" + pkg + ":" + version + ":" + arch,
		PackageName: pkg, PackageType: artifactregistrypb.AptArtifact_BINARY, Architecture: arch, Component: "main", ControlFile: []byte(control),
	}}}, nil
}

const aptComponent = "main"

func (a *artReq) serveApt() {
	if !a.read() {
		a.plain(405, "Method not allowed")
		return
	}
	if a.repo.Mode != artifactregistrypb.Repository_STANDARD_REPOSITORY {
		a.plain(404, "gcp-local serves standard apt repositories only.")
		return
	}
	kind, rest, _ := strings.Cut(a.rest, "/")
	if kind == "pool" {
		a.aptPool(rest)
		return
	}
	files, err := filesWithMeta(a.db, a.repo.Name)
	if err != nil {
		a.plain(500, err.Error())
		return
	}
	archs := map[string]bool{}
	for _, f := range files {
		archs[aptArch(f.Meta)] = true
	}
	index := func(arch string) []byte {
		var b bytes.Buffer
		for _, f := range files {
			// Architecture-independent packages are in every index.
			if fa := aptArch(f.Meta); fa == arch || (fa == "all" && arch != "all") {
				b.WriteString(a.aptStanza(f))
			}
		}
		return b.Bytes()
	}
	// A repository always has an amd64 index, even when it holds only
	// architecture-independent packages.
	var list []string
	for arch := range archs {
		list = append(list, arch)
	}
	if len(archs) == 0 || (len(archs) == 1 && archs["all"]) {
		list = append(list, "amd64")
	}
	sort.Strings(list)
	// There is no InRelease: gcp-local doesn't sign, and apt falls back to Release.
	if rest == "Release" {
		a.bytes("text/plain; charset=utf-8", a.aptRelease(list, index))
		return
	}
	for _, arch := range list {
		dir := aptComponent + "/binary-" + arch + "/"
		switch rest {
		case dir + "Packages":
			a.bytes("text/plain; charset=utf-8", index(arch))
			return
		case dir + "Packages.gz":
			a.bytes("application/gzip", gz(index(arch)))
			return
		}
	}
	a.plain(404, "Not found")
}

func aptArch(control string) string { return controlFields(control)["Architecture"] }

// aptStanza is a package's entry in Packages: its control fields, where to
// fetch it and its checksums.
func (a *artReq) aptStanza(f metaFile) string {
	content, ok := loadFile(a.db, a.repo.Name, f.Pkg, f.Version, f.Name)
	if !ok {
		return ""
	}
	m5, s1, s256 := md5.Sum(content.Content), sha1.Sum(content.Content), sha256.Sum256(content.Content)
	return strings.TrimRight(f.Meta, "\n") + "\n" +
		"Filename: pool/" + a.n.ID + "/" + f.Name + "\n" +
		fmt.Sprintf("Size: %d\nMD5sum: %s\nSHA1: %s\nSHA256: %s\n\n", len(content.Content),
			hex.EncodeToString(m5[:]), hex.EncodeToString(s1[:]), hex.EncodeToString(s256[:]))
}

func (a *artReq) aptRelease(archs []string, index func(string) []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "Origin: gcp-local\nLabel: %s\nSuite: %s\nCodename: %s\nDate: %s\nArchitectures: %s\nComponents: %s\nDescription: Artifact Registry repository %s\n",
		a.n.ID, a.n.ID, a.n.ID, a.s.now().UTC().Format("Mon, 02 Jan 2006 15:04:05 UTC"), strings.Join(archs, " "), aptComponent, a.n.ID)
	type entry struct {
		path string
		data []byte
	}
	var entries []entry
	for _, arch := range archs {
		p := index(arch)
		dir := aptComponent + "/binary-" + arch + "/"
		entries = append(entries, entry{dir + "Packages", p}, entry{dir + "Packages.gz", gz(p)})
	}
	b.WriteString("MD5Sum:\n")
	for _, e := range entries {
		s := md5.Sum(e.data)
		fmt.Fprintf(&b, " %s %d %s\n", hex.EncodeToString(s[:]), len(e.data), e.path)
	}
	b.WriteString("SHA256:\n")
	for _, e := range entries {
		s := sha256.Sum256(e.data)
		fmt.Fprintf(&b, " %s %d %s\n", hex.EncodeToString(s[:]), len(e.data), e.path)
	}
	return b.Bytes()
}

// gz compresses without a timestamp, so the same index hashes the same each time.
func gz(b []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	w.Write(b)
	w.Close()
	return out.Bytes()
}

func (a *artReq) aptPool(rest string) {
	file := strings.ReplaceAll(rest, ":", "%3a")
	files, _ := filesWithMeta(a.db, a.repo.Name)
	for _, f := range files {
		if f.Name == file {
			if c, ok := loadFile(a.db, a.repo.Name, f.Pkg, f.Version, f.Name); ok {
				a.bytes("application/vnd.debian.binary-package", c.Content)
				return
			}
		}
	}
	a.plain(404, "Not found")
}
