package artifactregistry

// Maven: GET and PUT of repository paths, with maven-metadata.xml and
// checksums generated. A package is GROUP:ARTIFACT, a version is the
// version directory, and a file is stored under its path in the repository.

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash"
	"net/http"
	"strings"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
)

var mavenChecksums = map[string]func() hash.Hash{
	".sha1": sha1.New, ".md5": md5.New, ".sha256": sha256.New, ".sha512": sha512.New,
}

const mavenMetadata = "maven-metadata.xml"

// mavenPath is what a repository path says about its file.
type mavenPath struct {
	pkg, version string // pkg is GROUP:ARTIFACT
	// artifactLevel marks GROUP/ARTIFACT/maven-metadata.xml, which lists the
	// versions and is generated.
	artifactLevel bool
}

func parseMavenPath(p string) (mavenPath, bool) {
	seg := strings.Split(strings.Trim(p, "/"), "/")
	if len(seg) < 3 {
		return mavenPath{}, false
	}
	file := seg[len(seg)-1]
	dir := seg[:len(seg)-1]
	if file == mavenMetadata && !strings.HasSuffix(dir[len(dir)-1], "-SNAPSHOT") {
		return mavenPath{pkg: strings.Join(dir[:len(dir)-1], ".") + ":" + dir[len(dir)-1], artifactLevel: true}, true
	}
	if len(seg) < 4 {
		return mavenPath{}, false
	}
	return mavenPath{pkg: strings.Join(seg[:len(seg)-3], ".") + ":" + seg[len(seg)-3], version: seg[len(seg)-2]}, true
}

func mavenType(name string) string {
	switch {
	case strings.HasSuffix(name, ".jar"), strings.HasSuffix(name, ".war"):
		return "application/java-archive"
	case strings.HasSuffix(name, ".pom"), strings.HasSuffix(name, ".xml"):
		return "application/xml"
	case strings.HasSuffix(name, ".sha1"), strings.HasSuffix(name, ".md5"), strings.HasSuffix(name, ".sha256"), strings.HasSuffix(name, ".sha512"), strings.HasSuffix(name, ".asc"):
		return "text/plain"
	}
	return "application/octet-stream"
}

func (a *artReq) serveMaven() {
	p := strings.Trim(a.rest, "/")
	if p == "" {
		a.plain(404, "Not found")
		return
	}
	switch a.r.Method {
	case http.MethodGet, http.MethodHead:
		a.mavenGet(p)
	case http.MethodPut:
		a.mavenPut(p)
	default:
		a.plain(405, "Method not allowed")
	}
}

func (a *artReq) mavenGet(p string) {
	for ext, h := range mavenChecksums {
		if strings.HasSuffix(p, ext) {
			if body, ok := a.mavenContent(strings.TrimSuffix(p, ext)); ok {
				sum := h()
				sum.Write(body)
				a.bytes("text/plain", []byte(hex.EncodeToString(sum.Sum(nil))))
				return
			}
			// A remote repository's checksum for something it hasn't fetched.
			for _, leaf := range a.leaves() {
				if leaf.remote() {
					if body, ctype, ok := leaf.upstreamDoc(p, "", 100*365*24*time.Hour); ok {
						a.bytes(ctype, body)
						return
					}
				}
			}
			a.plain(404, "Not found")
			return
		}
	}
	body, ok := a.mavenContent(p)
	if !ok {
		a.plain(404, "Not found")
		return
	}
	a.bytes(mavenType(p), body)
}

// mavenContent is the file at a repository path: generated for an
// artifact's maven-metadata.xml, stored for everything else.
func (a *artReq) mavenContent(p string) ([]byte, bool) {
	mp, ok := parseMavenPath(p)
	if !ok {
		return nil, false
	}
	if mp.artifactLevel {
		versions := map[string]bool{}
		found := false
		for _, leaf := range a.leaves() {
			vs, ok := leaf.mavenVersions(mp.pkg, p)
			found = found || ok
			for _, v := range vs {
				versions[v] = true
			}
		}
		if !found {
			return nil, false
		}
		var all []string
		for v := range versions {
			all = append(all, v)
		}
		return mavenMetadataXML(mp.pkg, sortedVersions(all), a.s.now()), true
	}
	for _, leaf := range a.leaves() {
		if f, ok := leaf.mavenFile(mp, p); ok {
			return f.Content, true
		}
	}
	return nil, false
}

func (a *artReq) mavenFile(mp mavenPath, p string) (fileRow, bool) {
	if a.remote() && strings.HasSuffix(p, "/"+mavenMetadata) {
		// A snapshot's metadata changes; ask again after a while.
		body, _, ok := a.upstreamDoc(p, "", metadataTTL)
		return fileRow{Content: body}, ok
	}
	return a.cachedFile(mp.pkg, mp.version, p, p)
}

// mavenVersions lists the versions of GROUP:ARTIFACT a repository holds, and
// whether it knows the artifact at all.
func (a *artReq) mavenVersions(pkg, p string) ([]string, bool) {
	if a.remote() {
		body, _, ok := a.upstreamDoc(p, "", metadataTTL)
		if !ok {
			return nil, false
		}
		var md struct {
			Versions []string `xml:"versioning>versions>version"`
		}
		if xml.Unmarshal(body, &md) != nil {
			return nil, false
		}
		return md.Versions, true
	}
	vs, err := listVersionRows(a.db, a.repo.Name, pkg)
	if err != nil || len(vs) == 0 {
		return nil, false
	}
	var out []string
	for _, v := range vs {
		out = append(out, v.Version)
	}
	return out, true
}

func mavenMetadataXML(pkg string, versions []string, now time.Time) []byte {
	group, artifact, _ := strings.Cut(pkg, ":")
	var b bytes.Buffer
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<metadata>\n")
	fmt.Fprintf(&b, "  <groupId>%s</groupId>\n  <artifactId>%s</artifactId>\n  <versioning>\n", esc(group), esc(artifact))
	if len(versions) > 0 {
		fmt.Fprintf(&b, "    <latest>%s</latest>\n", esc(versions[len(versions)-1]))
	}
	for i := len(versions) - 1; i >= 0; i-- {
		if !strings.HasSuffix(versions[i], "-SNAPSHOT") {
			fmt.Fprintf(&b, "    <release>%s</release>\n", esc(versions[i]))
			break
		}
	}
	b.WriteString("    <versions>\n")
	for _, v := range versions {
		fmt.Fprintf(&b, "      <version>%s</version>\n", esc(v))
	}
	b.WriteString("    </versions>\n")
	fmt.Fprintf(&b, "    <lastUpdated>%s</lastUpdated>\n  </versioning>\n</metadata>\n", now.UTC().Format("20060102150405"))
	return b.Bytes()
}

func esc(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (a *artReq) mavenPut(p string) {
	if !a.writable() {
		return
	}
	for ext := range mavenChecksums {
		if strings.HasSuffix(p, ext) {
			a.w.WriteHeader(http.StatusCreated) // generated on request
			return
		}
	}
	mp, ok := parseMavenPath(p)
	if !ok {
		a.plain(400, "Use GROUP_PATH/ARTIFACT/VERSION/FILE, like com/example/app/1.0/app-1.0.jar.")
		return
	}
	if mp.artifactLevel {
		a.w.WriteHeader(http.StatusCreated) // generated on request
		return
	}
	snapshot := strings.HasSuffix(mp.version, "-SNAPSHOT")
	cfg := a.repo.GetMavenConfig()
	switch {
	case cfg.GetVersionPolicy() == artifactregistrypb.Repository_MavenRepositoryConfig_RELEASE && snapshot:
		a.plain(400, "Repository "+a.n.ID+" takes release versions only; "+mp.version+" is a snapshot.")
		return
	case cfg.GetVersionPolicy() == artifactregistrypb.Repository_MavenRepositoryConfig_SNAPSHOT && !snapshot:
		a.plain(400, "Repository "+a.n.ID+" takes snapshot versions only; "+mp.version+" is a release.")
		return
	}
	if old, ok := loadFile(a.db, a.repo.Name, mp.pkg, mp.version, p); ok && !bytes.Equal(old.Content, a.body) && !strings.HasSuffix(p, "/"+mavenMetadata) {
		if !snapshot || !cfg.GetAllowSnapshotOverwrites() {
			a.plain(409, "Conflict: "+p+" already exists, and "+mp.version+" can't be overwritten.")
			return
		}
	}
	if _, err := a.s.putFileLocked(a.db, a.repo.Name, mp.pkg, mp.version, p, a.body, false); err != nil {
		a.plain(500, err.Error())
		return
	}
	a.w.WriteHeader(http.StatusCreated)
}
