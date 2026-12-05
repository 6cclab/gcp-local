package artifactregistry

// yum: a repodata repository for dnf and yum, with one primary index built
// from the stored packages. Packages come in through the API's
// yumArtifacts:create upload; the repository is
//
//	baseurl=http://localhost:PORT/yum/projects/PROJECT/REPOSITORY
//
// A remote yum repository passes its custom upstream's paths
// through and caches what it fetches.

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// rpmInfo is what the primary index says about a package.
type rpmInfo struct {
	Name, Version, Release, Arch, Summary, Description, License, URL, SourceRPM, Packager, Vendor string
	Epoch                                                                                         int
	BuildTime                                                                                     int64
	InstalledSize                                                                                 int64
}

const (
	rpmTagName      = 1000
	rpmTagVersion   = 1001
	rpmTagRelease   = 1002
	rpmTagEpoch     = 1003
	rpmTagSummary   = 1004
	rpmTagDesc      = 1005
	rpmTagBuildTime = 1006
	rpmTagVendor    = 1011
	rpmTagSize      = 1009
	rpmTagLicense   = 1014
	rpmTagPackager  = 1015
	rpmTagURL       = 1020
	rpmTagArch      = 1022
	rpmTagSourceRPM = 1044
)

// parseRPM reads an rpm's header: the lead, the signature header (skipped)
// and the main header's tags.
func parseRPM(b []byte) (rpmInfo, error) {
	var info rpmInfo
	if len(b) < 96 || !bytes.HasPrefix(b, []byte{0xed, 0xab, 0xee, 0xdb}) {
		return info, fmt.Errorf("not an rpm file")
	}
	pos := 96
	_, end, err := rpmHeader(b, pos)
	if err != nil {
		return info, fmt.Errorf("signature header: %w", err)
	}
	pos = (end + 7) &^ 7
	tags, _, err := rpmHeader(b, pos)
	if err != nil {
		return info, fmt.Errorf("header: %w", err)
	}
	str := func(tag uint32) string { return tags.str(tag) }
	info = rpmInfo{Name: str(rpmTagName), Version: str(rpmTagVersion), Release: str(rpmTagRelease), Arch: str(rpmTagArch),
		Summary: str(rpmTagSummary), Description: str(rpmTagDesc), License: str(rpmTagLicense), URL: str(rpmTagURL),
		SourceRPM: str(rpmTagSourceRPM), Packager: str(rpmTagPackager), Vendor: str(rpmTagVendor),
		Epoch: int(tags.int(rpmTagEpoch)), BuildTime: tags.int(rpmTagBuildTime), InstalledSize: tags.int(rpmTagSize)}
	if info.Name == "" || info.Version == "" || info.Release == "" || info.Arch == "" {
		return info, fmt.Errorf("the header has no name, version, release and architecture")
	}
	return info, nil
}

type rpmTags map[uint32]struct {
	typ    uint32
	offset uint32
	count  uint32
	data   []byte
}

func (t rpmTags) str(tag uint32) string {
	e, ok := t[tag]
	if !ok || int(e.offset) >= len(e.data) {
		return ""
	}
	s := e.data[e.offset:]
	if i := bytes.IndexByte(s, 0); i >= 0 {
		s = s[:i]
	}
	return string(s)
}

func (t rpmTags) int(tag uint32) int64 {
	e, ok := t[tag]
	if !ok || int(e.offset)+4 > len(e.data) {
		return 0
	}
	return int64(binary.BigEndian.Uint32(e.data[e.offset:]))
}

// rpmHeader reads one header structure at pos, and returns where it ends.
func rpmHeader(b []byte, pos int) (rpmTags, int, error) {
	if len(b) < pos+16 || !bytes.HasPrefix(b[pos:], []byte{0x8e, 0xad, 0xe8, 0x01}) {
		return nil, 0, fmt.Errorf("missing header magic")
	}
	n := int(binary.BigEndian.Uint32(b[pos+8:]))
	size := int(binary.BigEndian.Uint32(b[pos+12:]))
	idx := pos + 16
	dataStart := idx + n*16
	end := dataStart + size
	if n > 1<<16 || end > len(b) {
		return nil, 0, fmt.Errorf("truncated header")
	}
	data := b[dataStart:end]
	tags := rpmTags{}
	for i := 0; i < n; i++ {
		e := b[idx+i*16:]
		tag := binary.BigEndian.Uint32(e)
		tags[tag] = struct {
			typ, offset, count uint32
			data               []byte
		}{binary.BigEndian.Uint32(e[4:]), binary.BigEndian.Uint32(e[8:]), binary.BigEndian.Uint32(e[12:]), data}
	}
	return tags, end, nil
}

func rpmFileName(i rpmInfo) string {
	return i.Name + "-" + i.Version + "-" + i.Release + "." + i.Arch + ".rpm"
}

func rpmVersion(i rpmInfo) string {
	v := i.Version + "-" + i.Release
	if i.Epoch > 0 {
		v = fmt.Sprintf("%d:%s", i.Epoch, v)
	}
	return v
}

func (s *Service) uploadYum(db *sql.DB, repo *artifactregistrypb.Repository, n repoName, data []byte, _ string) (proto.Message, error) {
	info, err := parseRPM(data)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Can't read the rpm: %v.", err)
	}
	name, version := rpmFileName(info), rpmVersion(info)
	if _, ok := loadFile(db, repo.Name, info.Name, version, name); ok {
		return nil, status.Errorf(codes.AlreadyExists, "%s already exists in %s.", name, n.ID)
	}
	if err := s.storeRPM(db, repo, info, name, version, data, false); err != nil {
		return nil, err
	}
	return &artifactregistrypb.ImportYumArtifactsResponse{YumArtifacts: []*artifactregistrypb.YumArtifact{{
		Name:        n.String() + "/yumArtifacts/" + info.Name + ":" + version + ":" + info.Arch,
		PackageName: info.Name, PackageType: artifactregistrypb.YumArtifact_BINARY, Architecture: info.Arch,
	}}}, nil
}

func (s *Service) storeRPM(db *sql.DB, repo *artifactregistrypb.Repository, info rpmInfo, name, version string, data []byte, fetched bool) error {
	if _, err := s.putFileLocked(db, repo.Name, info.Name, version, name, data, fetched); err != nil {
		return err
	}
	meta, _ := json.Marshal(info)
	return setFileMeta(db, repo.Name, fileRow{Pkg: info.Name, Version: version, Name: name}, string(meta))
}

func (a *artReq) serveYum() {
	if !a.read() {
		a.plain(405, "Method not allowed")
		return
	}
	if a.repo.Mode == artifactregistrypb.Repository_VIRTUAL_REPOSITORY {
		a.plain(404, "gcp-local serves standard and remote yum repositories only.")
		return
	}
	if a.remote() {
		a.yumRemote()
		return
	}
	switch {
	case a.rest == "repodata/repomd.xml":
		primary, err := a.yumPrimary()
		if err != nil {
			a.plain(500, err.Error())
			return
		}
		zipped := gz(primary)
		open, packed := sha256.Sum256(primary), sha256.Sum256(zipped)
		ts := a.s.now().Unix()
		a.bytes("application/xml", []byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<repomd xmlns="http://linux.duke.edu/metadata/repo" xmlns:rpm="http://linux.duke.edu/metadata/rpm">
  <revision>%d</revision>
  <data type="primary">
    <checksum type="sha256">%s</checksum>
    <open-checksum type="sha256">%s</open-checksum>
    <location href="repodata/primary.xml.gz"/>
    <timestamp>%d</timestamp>
    <size>%d</size>
    <open-size>%d</open-size>
  </data>
</repomd>
`, ts, hex.EncodeToString(packed[:]), hex.EncodeToString(open[:]), ts, len(zipped), len(primary))))
	case a.rest == "repodata/primary.xml.gz":
		primary, err := a.yumPrimary()
		if err != nil {
			a.plain(500, err.Error())
			return
		}
		a.bytes("application/gzip", gz(primary))
	case strings.HasPrefix(a.rest, "Packages/"):
		name := path.Base(a.rest)
		files, _ := filesWithMeta(a.db, a.repo.Name)
		for _, f := range files {
			if f.Name == name {
				if c, ok := loadFile(a.db, a.repo.Name, f.Pkg, f.Version, f.Name); ok {
					a.bytes("application/x-rpm", c.Content)
					return
				}
			}
		}
		a.plain(404, "Not found")
	default:
		a.plain(404, "Not found")
	}
}

// yumPrimary builds primary.xml: one entry per stored rpm.
func (a *artReq) yumPrimary() ([]byte, error) {
	files, err := filesWithMeta(a.db, a.repo.Name)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?>
<metadata xmlns="http://linux.duke.edu/metadata/common" xmlns:rpm="http://linux.duke.edu/metadata/rpm" packages="%d">
`, len(files))
	for _, f := range files {
		var i rpmInfo
		if json.Unmarshal([]byte(f.Meta), &i) != nil {
			continue
		}
		evr := fmt.Sprintf(`epoch="%d" ver="%s" rel="%s"`, i.Epoch, esc(i.Version), esc(i.Release))
		fmt.Fprintf(&b, `<package type="rpm">
  <name>%s</name>
  <arch>%s</arch>
  <version %s/>
  <checksum type="sha256" pkgid="YES">%s</checksum>
  <summary>%s</summary>
  <description>%s</description>
  <packager>%s</packager>
  <url>%s</url>
  <time file="%d" build="%d"/>
  <size package="%d" installed="%d" archive="0"/>
  <location href="Packages/%s"/>
  <format>
    <rpm:license>%s</rpm:license>
    <rpm:vendor>%s</rpm:vendor>
    <rpm:sourcerpm>%s</rpm:sourcerpm>
    <rpm:provides>
      <rpm:entry name="%s" flags="EQ" %s/>
    </rpm:provides>
  </format>
</package>
`, esc(i.Name), esc(i.Arch), evr, f.SHA256, esc(i.Summary), esc(i.Description), esc(i.Packager), esc(i.URL),
			f.Created.Unix(), i.BuildTime, f.Size, i.InstalledSize, esc(f.Name), esc(i.License), esc(i.Vendor), esc(i.SourceRPM), esc(i.Name), evr)
	}
	b.WriteString("</metadata>\n")
	return b.Bytes(), nil
}

// yumRemote passes a path through to the upstream: repodata/repomd.xml is
// asked for again after a while, everything else is cached for good.
func (a *artReq) yumRemote() {
	rel := a.rest
	ttl := 100 * 365 * 24 * time.Hour
	if strings.HasSuffix(rel, "repomd.xml") {
		ttl = metadataTTL
	}
	if strings.HasSuffix(rel, ".rpm") {
		name := path.Base(rel)
		files, _ := filesWithMeta(a.db, a.repo.Name)
		for _, f := range files {
			if f.Name == name {
				if c, ok := loadFile(a.db, a.repo.Name, f.Pkg, f.Version, f.Name); ok {
					a.bytes("application/x-rpm", c.Content)
					return
				}
			}
		}
		body, _, code := a.fetch(rel, "")
		if code != http.StatusOK {
			a.plain(404, "Not found")
			return
		}
		if info, err := parseRPM(body); err == nil {
			a.s.storeRPM(a.db, a.repo, info, name, rpmVersion(info), body, true)
		}
		a.bytes("application/x-rpm", body)
		return
	}
	body, ctype, ok := a.upstreamDoc(rel, "", ttl)
	if !ok {
		a.plain(404, "Not found")
		return
	}
	a.bytes(ctype, body)
}
