package artifactregistry

// Client tests for the native formats. Each drives the protocol with
// net/http the way the tool does (npm publish, mvn deploy, twine upload,
// apt-get, dnf, go get), lists what it stored through the API, fetches it,
// deletes it through the API, and checks the tool no longer sees it.

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/types/known/durationpb"
)

// get does an HTTP request against the registry and returns the status and body.
func (e *env) do(method, path string, body []byte, headers ...string) (int, []byte, http.Header) {
	e.t.Helper()
	return doHTTP(e.t, method, "http://"+e.host+path, body, headers...)
}

func doHTTP(t *testing.T, method, target string, body []byte, headers ...string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func (e *env) want(method, path string, body []byte, code int, headers ...string) []byte {
	e.t.Helper()
	got, b, _ := e.do(method, path, body, headers...)
	if got != code {
		e.t.Fatalf("%s %s: status %d, want %d\n%s", method, path, got, code, b)
	}
	return b
}

func (e *env) waitDelete(opErr error) {
	e.t.Helper()
	if opErr != nil {
		e.t.Fatal(opErr)
	}
}

func repoPath(id string) string { return loc + "/repositories/" + id }

func (e *env) files(repo string) []*artifactregistrypb.File {
	e.t.Helper()
	var out []*artifactregistrypb.File
	it := e.client.ListFiles(e.ctx, &artifactregistrypb.ListFilesRequest{Parent: repoPath(repo)})
	for {
		f, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, f)
	}
}

func (e *env) packages(repo string) []string {
	e.t.Helper()
	var out []string
	it := e.client.ListPackages(e.ctx, &artifactregistrypb.ListPackagesRequest{Parent: repoPath(repo)})
	for {
		p, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, p.Name)
	}
}

func (e *env) versions(pkg string) []*artifactregistrypb.Version {
	e.t.Helper()
	var out []*artifactregistrypb.Version
	it := e.client.ListVersions(e.ctx, &artifactregistrypb.ListVersionsRequest{Parent: pkg, View: artifactregistrypb.VersionView_FULL})
	for {
		v, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, v)
	}
}

func (e *env) deletePackage(name string) {
	e.t.Helper()
	op, err := e.client.DeletePackage(e.ctx, &artifactregistrypb.DeletePackageRequest{Name: name})
	if err != nil {
		e.t.Fatal(err)
	}
	e.waitDelete(op.Wait(e.ctx))
}

// ---- Fixtures: the files the tools upload ----

func tarGz(files map[string]string) []byte {
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(content))})
		tw.Write([]byte(content))
	}
	tw.Close()
	gz.Close()
	return out.Bytes()
}

func arMember(name string, data []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", name, 0, 0, 0, "100644", len(data))
	b.Write(data)
	if len(data)%2 == 1 {
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// deb builds a .deb with a gzip control archive.
func deb(name, version, arch string) []byte {
	control := fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: Test <test@example.com>\nInstalled-Size: 10\nDepends: libc6\nDescription: A test package\n long description\n", name, version, arch)
	var b bytes.Buffer
	b.WriteString("!<arch>\n")
	b.Write(arMember("debian-binary", []byte("2.0\n")))
	b.Write(arMember("control.tar.gz", tarGz(map[string]string{"./control": control})))
	b.Write(arMember("data.tar.gz", tarGz(map[string]string{"./usr/share/doc/" + name + "/README": "hello\n"})))
	return b.Bytes()
}

type rpmEntry struct {
	tag, typ uint32
	str      string
	num      uint32
}

func rpmHeaderBytes(entries []rpmEntry) []byte {
	var index, data bytes.Buffer
	for _, e := range entries {
		binary.Write(&index, binary.BigEndian, []uint32{e.tag, e.typ, uint32(data.Len()), 1})
		switch e.typ {
		case 6:
			data.WriteString(e.str)
			data.WriteByte(0)
		case 4:
			for data.Len()%4 != 0 {
				data.WriteByte(0)
			}
			index.Truncate(index.Len() - 16)
			binary.Write(&index, binary.BigEndian, []uint32{e.tag, e.typ, uint32(data.Len()), 1})
			binary.Write(&data, binary.BigEndian, e.num)
		}
	}
	var out bytes.Buffer
	out.Write([]byte{0x8e, 0xad, 0xe8, 0x01, 0, 0, 0, 0})
	binary.Write(&out, binary.BigEndian, []uint32{uint32(len(entries)), uint32(data.Len())})
	out.Write(index.Bytes())
	out.Write(data.Bytes())
	return out.Bytes()
}

// rpm builds the headers of an rpm, with no payload.
func rpm(name, version, release, arch string) []byte {
	var b bytes.Buffer
	lead := make([]byte, 96)
	copy(lead, []byte{0xed, 0xab, 0xee, 0xdb, 3, 0})
	b.Write(lead)
	sig := rpmHeaderBytes(nil)
	b.Write(sig)
	for b.Len()%8 != 0 {
		b.WriteByte(0)
	}
	b.Write(rpmHeaderBytes([]rpmEntry{
		{tag: rpmTagName, typ: 6, str: name}, {tag: rpmTagVersion, typ: 6, str: version}, {tag: rpmTagRelease, typ: 6, str: release},
		{tag: rpmTagSummary, typ: 6, str: "A test package"}, {tag: rpmTagDesc, typ: 6, str: "Longer words."},
		{tag: rpmTagBuildTime, typ: 4, num: 1700000000}, {tag: rpmTagSize, typ: 4, num: 1234},
		{tag: rpmTagLicense, typ: 6, str: "MIT"}, {tag: rpmTagArch, typ: 6, str: arch},
	}))
	return b.Bytes()
}

func goZip(module, version, goMod string) []byte {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	prefix := module + "@" + version + "/"
	for name, content := range map[string]string{"go.mod": goMod, "lib.go": "package lib\n"} {
		w, _ := zw.Create(prefix + name)
		w.Write([]byte(content))
	}
	zw.Close()
	return b.Bytes()
}

func npmPublishBody(name, version, tag string, tarball []byte) []byte {
	file := name + "-" + version + ".tgz"
	body, _ := json.Marshal(map[string]any{
		"_id": name, "name": name,
		"dist-tags": map[string]string{tag: version},
		"versions": map[string]any{version: map[string]any{
			"name": name, "version": version, "description": "a package", "_id": name + "@" + version,
			"dist": map[string]string{"tarball": "http://registry.npmjs.org/" + name + "/-/" + file},
		}},
		"_attachments": map[string]any{file: map[string]any{
			"content_type": "application/octet-stream", "data": base64.StdEncoding.EncodeToString(tarball), "length": len(tarball),
		}},
	})
	return body
}

// ---- npm ----

func TestNPMClient(t *testing.T) {
	e := newEnv(t)
	e.repo("npm", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM})
	base := "/npm/my-project/npm/"
	tgz := []byte("tarball-bytes")

	// npm publish: a PUT of the packument with the tarball attached.
	e.want("PUT", base+"left-pad", npmPublishBody("left-pad", "1.0.0", "latest", tgz), 200)
	e.want("PUT", base+"@acme%2fwidget", npmPublishBody("@acme/widget", "2.1.0", "latest", []byte("widget")), 200)
	if code, body, _ := e.do("PUT", base+"left-pad", npmPublishBody("left-pad", "1.0.0", "latest", tgz)); code != 409 {
		t.Fatalf("publishing over a version: %d %s", code, body)
	}

	// npm install: the packument says where the tarball is.
	var doc struct {
		DistTags map[string]string `json:"dist-tags"`
		Versions map[string]struct {
			Dist struct{ Tarball, Shasum, Integrity string }
		}
	}
	if err := json.Unmarshal(e.want("GET", base+"left-pad", nil, 200), &doc); err != nil {
		t.Fatal(err)
	}
	dist := doc.Versions["1.0.0"].Dist
	sum := sha1.Sum(tgz)
	if doc.DistTags["latest"] != "1.0.0" || dist.Shasum != hex.EncodeToString(sum[:]) || !strings.HasPrefix(dist.Integrity, "sha512-") {
		t.Fatalf("packument: %+v", doc)
	}
	if want := "http://" + e.host + "/npm/my-project/npm/left-pad/-/left-pad-1.0.0.tgz"; dist.Tarball != want {
		t.Fatalf("tarball URL %q, want %q", dist.Tarball, want)
	}
	code, body, _ := doHTTP(t, "GET", dist.Tarball, nil)
	if code != 200 || !bytes.Equal(body, tgz) {
		t.Fatalf("tarball: %d %q", code, body)
	}
	e.want("GET", base+"@acme/widget/-/widget-2.1.0.tgz", nil, 200)

	// The API lists the same packages, versions, files and tags.
	pkgs := e.packages("npm")
	if len(pkgs) != 2 || pkgs[0] != repoPath("npm")+"/packages/%40acme%2Fwidget" && pkgs[0] != repoPath("npm")+"/packages/@acme%2Fwidget" {
		t.Fatalf("packages: %v", pkgs)
	}
	pkg := repoPath("npm") + "/packages/left-pad"
	vs := e.versions(pkg)
	if len(vs) != 1 || vs[0].Name != pkg+"/versions/1.0.0" || len(vs[0].RelatedTags) != 1 || vs[0].RelatedTags[0].Name != pkg+"/tags/latest" {
		t.Fatalf("versions: %v", vs)
	}
	files := e.files("npm")
	if len(files) != 2 {
		t.Fatalf("files: %v", files)
	}
	f, err := e.client.GetFile(e.ctx, &artifactregistrypb.GetFileRequest{Name: repoPath("npm") + "/files/left-pad:1.0.0:left-pad-1.0.0.tgz"})
	if err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256(tgz)
	if f.SizeBytes != int64(len(tgz)) || hex.EncodeToString(f.Hashes[0].Value) != hex.EncodeToString(wantSum[:]) || f.Owner != vs[0].Name {
		t.Fatalf("file: %v", f)
	}
	npmList, err := e.client.GetNpmPackage(e.ctx, &artifactregistrypb.GetNpmPackageRequest{Name: repoPath("npm") + "/npmPackages/left-pad:1.0.0"})
	if err != nil || npmList.Version != "1.0.0" || npmList.Tags[0] != "latest" {
		t.Fatalf("npm package: %v %v", npmList, err)
	}

	// dist-tags move with the tool and show in the API.
	e.want("PUT", base+"-/package/left-pad/dist-tags/beta", []byte(`"1.0.0"`), 200)
	tag, err := e.client.GetTag(e.ctx, &artifactregistrypb.GetTagRequest{Name: pkg + "/tags/beta"})
	if err != nil || tag.Version != pkg+"/versions/1.0.0" {
		t.Fatalf("tag: %v %v", tag, err)
	}
	if err := e.client.DeleteTag(e.ctx, &artifactregistrypb.DeleteTagRequest{Name: pkg + "/tags/beta"}); err != nil {
		t.Fatal(err)
	}
	var tags map[string]string
	json.Unmarshal(e.want("GET", base+"-/package/left-pad/dist-tags", nil, 200), &tags)
	if len(tags) != 1 || tags["latest"] != "1.0.0" {
		t.Fatalf("dist-tags: %v", tags)
	}

	// Deleting a tagged version needs force; then the tool no longer sees it.
	if _, err := e.client.DeleteVersion(e.ctx, &artifactregistrypb.DeleteVersionRequest{Name: pkg + "/versions/1.0.0"}); err == nil {
		t.Fatal("deleted a tagged version without force")
	}
	op, err := e.client.DeleteVersion(e.ctx, &artifactregistrypb.DeleteVersionRequest{Name: pkg + "/versions/1.0.0", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	e.waitDelete(op.Wait(e.ctx))
	e.want("GET", base+"left-pad", nil, 404)
	e.want("GET", base+"left-pad/-/left-pad-1.0.0.tgz", nil, 404)
	e.deletePackage(repoPath("npm") + "/packages/@acme%2Fwidget")
	e.want("GET", base+"@acme%2fwidget", nil, 404)
	if len(e.packages("npm")) != 0 || len(e.files("npm")) != 0 {
		t.Fatal("something is left after the deletes")
	}
}

// ---- Maven ----

func TestMavenClient(t *testing.T) {
	e := newEnv(t)
	e.repo("maven", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_MAVEN,
		FormatConfig: &artifactregistrypb.Repository_MavenConfig{MavenConfig: &artifactregistrypb.Repository_MavenRepositoryConfig{
			VersionPolicy: artifactregistrypb.Repository_MavenRepositoryConfig_RELEASE}}})
	base := "/maven/my-project/maven/com/example/app/"
	jar, pom := []byte("jar-bytes"), []byte("<project/>")

	// mvn deploy: the metadata is absent, then each file and its checksum are PUT.
	e.want("GET", base+"maven-metadata.xml", nil, 404)
	e.want("PUT", base+"1.0/app-1.0.jar", jar, 201)
	e.want("PUT", base+"1.0/app-1.0.jar.sha1", []byte("ignored"), 201)
	e.want("PUT", base+"1.0/app-1.0.pom", pom, 201)
	e.want("PUT", base+"1.1/app-1.1.jar", jar, 201)
	e.want("PUT", base+"maven-metadata.xml", []byte("<metadata/>"), 201)
	if code, _, _ := e.do("PUT", base+"1.0/app-1.0.jar", []byte("other"), "Content-Type", "x"); code != 409 {
		t.Fatalf("overwriting a release: %d", code)
	}
	if code, _, _ := e.do("PUT", base+"2.0-SNAPSHOT/app-2.0-SNAPSHOT.jar", jar); code != 400 {
		t.Fatalf("a snapshot in a release repository: %d", code)
	}

	if got := e.want("GET", base+"1.0/app-1.0.jar", nil, 200); !bytes.Equal(got, jar) {
		t.Fatalf("jar: %q", got)
	}
	sum := sha1.Sum(jar)
	if got := e.want("GET", base+"1.0/app-1.0.jar.sha1", nil, 200); string(got) != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha1: %q", got)
	}
	md := string(e.want("GET", base+"maven-metadata.xml", nil, 200))
	for _, want := range []string{"<groupId>com.example</groupId>", "<artifactId>app</artifactId>", "<release>1.1</release>", "<version>1.0</version>", "<version>1.1</version>", "<lastUpdated>20261203120000</lastUpdated>"} {
		if !strings.Contains(md, want) {
			t.Fatalf("maven-metadata.xml lacks %s:\n%s", want, md)
		}
	}

	pkg := repoPath("maven") + "/packages/com.example:app"
	if got := e.packages("maven"); len(got) != 1 || got[0] != pkg {
		t.Fatalf("packages: %v", got)
	}
	if got := e.versions(pkg); len(got) != 2 {
		t.Fatalf("versions: %v", got)
	}
	var names []string
	for _, f := range e.files("maven") {
		names = append(names, f.Name)
	}
	if want := repoPath("maven") + "/files/com%2Fexample%2Fapp%2F1.0%2Fapp-1.0.jar"; !contains(names, want) || len(names) != 3 {
		t.Fatalf("files: %v", names)
	}
	art, err := e.client.GetMavenArtifact(e.ctx, &artifactregistrypb.GetMavenArtifactRequest{Name: repoPath("maven") + "/mavenArtifacts/com.example:app:1.0"})
	if err != nil || art.GroupId != "com.example" || art.ArtifactId != "app" || art.Version != "1.0" {
		t.Fatalf("maven artifact: %v %v", art, err)
	}

	op, err := e.client.DeleteFile(e.ctx, &artifactregistrypb.DeleteFileRequest{Name: repoPath("maven") + "/files/com%2Fexample%2Fapp%2F1.1%2Fapp-1.1.jar"})
	if err != nil {
		t.Fatal(err)
	}
	e.waitDelete(op.Wait(e.ctx))
	e.want("GET", base+"1.1/app-1.1.jar", nil, 404)
	if md := string(e.want("GET", base+"maven-metadata.xml", nil, 200)); strings.Contains(md, "1.1") {
		t.Fatalf("metadata still lists 1.1:\n%s", md)
	}
	e.deletePackage(pkg)
	e.want("GET", base+"1.0/app-1.0.jar", nil, 404)
	e.want("GET", base+"maven-metadata.xml", nil, 404)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ---- Python ----

func twineUpload(name, version, file string, content []byte) ([]byte, string) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	sum := sha256.Sum256(content)
	for k, v := range map[string]string{":action": "file_upload", "protocol_version": "1", "name": name, "version": version,
		"filetype": "sdist", "sha256_digest": hex.EncodeToString(sum[:]), "requires_python": ">=3.8", "summary": "a package"} {
		w.WriteField(k, v)
	}
	part, _ := w.CreateFormFile("content", file)
	part.Write(content)
	w.Close()
	return b.Bytes(), w.FormDataContentType()
}

func TestPythonClient(t *testing.T) {
	e := newEnv(t)
	e.repo("py", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_PYTHON})
	base := "/python/my-project/py/"
	sdist := []byte("sdist-bytes")

	// twine upload: a multipart POST to the repository URL.
	body, ctype := twineUpload("My_Package", "1.0", "My_Package-1.0.tar.gz", sdist)
	e.want("POST", base, body, 200, "Content-Type", ctype)
	e.want("POST", base, body, 409, "Content-Type", ctype)

	// pip install: the simple index, in HTML and in PEP 691 JSON.
	html := string(e.want("GET", base+"simple/", nil, 200))
	if !strings.Contains(html, `<a href="my-package/">my-package</a>`) {
		t.Fatalf("index: %s", html)
	}
	sum := sha256.Sum256(sdist)
	html = string(e.want("GET", base+"simple/My_Package/", nil, 200))
	href := "http://" + e.host + "/python/my-project/py/packages/my-package/My_Package-1.0.tar.gz#sha256=" + hex.EncodeToString(sum[:])
	if !strings.Contains(html, `href="`+href+`"`) || !strings.Contains(html, `data-requires-python="&gt;=3.8"`) {
		t.Fatalf("package page: %s", html)
	}
	var page struct {
		Name  string
		Files []struct {
			Filename, URL string
			Hashes        map[string]string
		}
	}
	json.Unmarshal(e.want("GET", base+"simple/my-package/", nil, 200, "Accept", "application/vnd.pypi.simple.v1+json"), &page)
	if page.Name != "my-package" || len(page.Files) != 1 || page.Files[0].Hashes["sha256"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("json page: %+v", page)
	}
	if got := e.want("GET", base+"packages/my-package/My_Package-1.0.tar.gz", nil, 200); !bytes.Equal(got, sdist) {
		t.Fatalf("file: %q", got)
	}

	pkg := repoPath("py") + "/packages/my-package"
	if got := e.packages("py"); len(got) != 1 || got[0] != pkg {
		t.Fatalf("packages: %v", got)
	}
	if got := e.versions(pkg); len(got) != 1 || got[0].Name != pkg+"/versions/1.0" {
		t.Fatalf("versions: %v", got)
	}
	if got := e.files("py"); len(got) != 1 || got[0].Name != repoPath("py")+"/files/my-package:1.0:My_Package-1.0.tar.gz" {
		t.Fatalf("files: %v", got)
	}
	py, err := e.client.GetPythonPackage(e.ctx, &artifactregistrypb.GetPythonPackageRequest{Name: repoPath("py") + "/pythonPackages/my-package:1.0"})
	if err != nil || py.PackageName != "my-package" {
		t.Fatalf("python package: %v %v", py, err)
	}

	op, err := e.client.DeleteVersion(e.ctx, &artifactregistrypb.DeleteVersionRequest{Name: pkg + "/versions/1.0"})
	if err != nil {
		t.Fatal(err)
	}
	e.waitDelete(op.Wait(e.ctx))
	e.want("GET", base+"simple/my-package/", nil, 404)
	e.want("GET", base+"packages/my-package/My_Package-1.0.tar.gz", nil, 404)
}

// ---- Go ----

func TestGoClient(t *testing.T) {
	e := newEnv(t)
	e.repo("go", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_GO})
	base := "/go/my-project/go/"
	upload := "/upload/v1/" + repoPath("go") + "/goModules:create"
	module := "github.com/Acme/lib"

	for _, v := range []string{"v1.0.0", "v1.1.0", "v2.0.0-rc.1"} {
		zipped := goZip(module, v, "module "+module+"\n\ngo 1.22\n")
		var op struct {
			Done     bool
			Response struct{ Version string }
		}
		json.Unmarshal(e.want("POST", upload+"?modulePath="+url.QueryEscape(module)+"&version="+v, zipped, 200), &op)
		if !op.Done || op.Response.Version != v {
			t.Fatalf("upload operation: %+v", op)
		}
	}
	if code, _, _ := e.do("POST", upload+"?modulePath="+module+"&version=v1.0.0", goZip(module, "v1.0.0", "module x\n")); code != 409 {
		t.Fatalf("uploading a version twice: %d", code)
	}

	// go get: the proxy protocol, with the module path case-escaped.
	proxy := base + "github.com/!acme/lib/@v/"
	if got := string(e.want("GET", proxy+"list", nil, 200)); got != "v1.0.0\nv1.1.0\nv2.0.0-rc.1\n" {
		t.Fatalf("list: %q", got)
	}
	var info struct{ Version, Time string }
	json.Unmarshal(e.want("GET", proxy+"v1.1.0.info", nil, 200), &info)
	if info.Version != "v1.1.0" || info.Time != "2026-12-03T12:00:00Z" {
		t.Fatalf("info: %+v", info)
	}
	json.Unmarshal(e.want("GET", base+"github.com/!acme/lib/@latest", nil, 200), &info)
	if info.Version != "v1.1.0" {
		t.Fatalf("latest: %+v", info)
	}
	if got := string(e.want("GET", proxy+"v1.0.0.mod", nil, 200)); !strings.HasPrefix(got, "module "+module) {
		t.Fatalf("mod: %q", got)
	}
	zr := e.want("GET", proxy+"v1.0.0.zip", nil, 200)
	if r, err := zip.NewReader(bytes.NewReader(zr), int64(len(zr))); err != nil || len(r.File) != 2 {
		t.Fatalf("zip: %v", err)
	}
	e.want("GET", proxy+"v9.9.9.info", nil, 404)

	pkg := repoPath("go") + "/packages/" + strings.ReplaceAll(module, "/", "%2F")
	if got := e.versions(pkg); len(got) != 3 {
		t.Fatalf("versions: %v", got)
	}
	files := e.files("go")
	if len(files) != 6 {
		t.Fatalf("files: %v", files)
	}
	op, err := e.client.DeleteVersion(e.ctx, &artifactregistrypb.DeleteVersionRequest{Name: pkg + "/versions/v1.1.0"})
	if err != nil {
		t.Fatal(err)
	}
	e.waitDelete(op.Wait(e.ctx))
	e.want("GET", proxy+"v1.1.0.zip", nil, 404)
	if got := string(e.want("GET", proxy+"list", nil, 200)); got != "v1.0.0\nv2.0.0-rc.1\n" {
		t.Fatalf("list after delete: %q", got)
	}
}

// ---- apt ----

func TestAptClient(t *testing.T) {
	e := newEnv(t)
	e.repo("apt", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_APT})
	upload := "/upload/v1/" + repoPath("apt") + "/aptArtifacts:create"
	amd64, all := deb("hello", "1.0-1", "amd64"), deb("docs", "2.0", "all")

	e.want("POST", upload, amd64, 200)
	e.want("POST", upload, all, 200)
	if code, _, _ := e.do("POST", upload, amd64); code != 409 {
		t.Fatalf("uploading a package twice: %d", code)
	}

	// apt-get update: Release lists the indexes by hash, and the indexes hold each package.
	dist := "/apt/projects/my-project/dists/apt/"
	release := string(e.want("GET", dist+"Release", nil, 200))
	for _, want := range []string{"Suite: apt", "Architectures: all amd64", "Components: main", "main/binary-amd64/Packages.gz"} {
		if !strings.Contains(release, want) {
			t.Fatalf("Release lacks %q:\n%s", want, release)
		}
	}
	packages := e.want("GET", dist+"main/binary-amd64/Packages", nil, 200)
	sum := sha256.Sum256(packages)
	if !strings.Contains(release, hex.EncodeToString(sum[:])+fmt.Sprintf(" %d main/binary-amd64/Packages\n", len(packages))) {
		t.Fatalf("Release doesn't list the hash of Packages:\n%s", release)
	}
	index := string(packages)
	debSum := sha256.Sum256(amd64)
	for _, want := range []string{"Package: hello\n", "Depends: libc6\n", "Package: docs\n", "Filename: pool/apt/hello_1.0-1_amd64.deb\n", "SHA256: " + hex.EncodeToString(debSum[:])} {
		if !strings.Contains(index, want) {
			t.Fatalf("Packages lacks %q:\n%s", want, index)
		}
	}
	gzr, err := gzip.NewReader(bytes.NewReader(e.want("GET", dist+"main/binary-amd64/Packages.gz", nil, 200)))
	if err != nil {
		t.Fatal(err)
	}
	if unz, _ := io.ReadAll(gzr); !bytes.Equal(unz, packages) {
		t.Fatal("Packages.gz isn't Packages")
	}
	e.want("GET", dist+"InRelease", nil, 404)
	if got := e.want("GET", "/apt/projects/my-project/pool/apt/hello_1.0-1_amd64.deb", nil, 200); !bytes.Equal(got, amd64) {
		t.Fatal("the .deb isn't what was uploaded")
	}

	pkg := repoPath("apt") + "/packages/hello"
	if got := e.packages("apt"); len(got) != 2 {
		t.Fatalf("packages: %v", got)
	}
	if got := e.versions(pkg); len(got) != 1 || got[0].Name != pkg+"/versions/1.0-1" {
		t.Fatalf("versions: %v", got)
	}
	e.deletePackage(pkg)
	e.want("GET", "/apt/projects/my-project/pool/apt/hello_1.0-1_amd64.deb", nil, 404)
	if index := string(e.want("GET", dist+"main/binary-amd64/Packages", nil, 200)); strings.Contains(index, "Package: hello") {
		t.Fatalf("Packages still lists hello:\n%s", index)
	}
}

// ---- yum ----

func TestYumClient(t *testing.T) {
	e := newEnv(t)
	e.repo("yum", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_YUM})
	upload := "/upload/v1/" + repoPath("yum") + "/yumArtifacts:create"
	pkg := rpm("hello", "1.0", "1", "x86_64")
	e.want("POST", upload, pkg, 200)
	if code, _, _ := e.do("POST", upload, []byte("not an rpm")); code != 400 {
		t.Fatalf("uploading a file that isn't an rpm: %d", code)
	}

	// dnf makecache: repomd.xml points at primary, which describes the package.
	base := "/yum/projects/my-project/yum/"
	repomd := string(e.want("GET", base+"repodata/repomd.xml", nil, 200))
	zipped := e.want("GET", base+"repodata/primary.xml.gz", nil, 200)
	sum := sha256.Sum256(zipped)
	if !strings.Contains(repomd, `<checksum type="sha256">`+hex.EncodeToString(sum[:])+`</checksum>`) || !strings.Contains(repomd, `<location href="repodata/primary.xml.gz"/>`) {
		t.Fatalf("repomd.xml:\n%s", repomd)
	}
	gzr, err := gzip.NewReader(bytes.NewReader(zipped))
	if err != nil {
		t.Fatal(err)
	}
	primary, _ := io.ReadAll(gzr)
	for _, want := range []string{`packages="1"`, "<name>hello</name>", "<arch>x86_64</arch>", `ver="1.0" rel="1"`, `<location href="Packages/hello-1.0-1.x86_64.rpm"/>`, "<rpm:license>MIT</rpm:license>"} {
		if !strings.Contains(string(primary), want) {
			t.Fatalf("primary.xml lacks %q:\n%s", want, primary)
		}
	}
	if got := e.want("GET", base+"Packages/hello-1.0-1.x86_64.rpm", nil, 200); !bytes.Equal(got, pkg) {
		t.Fatal("the rpm isn't what was uploaded")
	}

	name := repoPath("yum") + "/packages/hello"
	if got := e.versions(name); len(got) != 1 || got[0].Name != name+"/versions/1.0-1" {
		t.Fatalf("versions: %v", got)
	}
	e.deletePackage(name)
	e.want("GET", base+"Packages/hello-1.0-1.x86_64.rpm", nil, 404)
	if primary := string(e.want("GET", base+"repodata/primary.xml.gz", nil, 200)); strings.Contains(unzip(t, []byte(primary)), "hello") {
		t.Fatal("primary.xml still lists hello")
	}
}

func unzip(t *testing.T, b []byte) string {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(r)
	return string(out)
}

// ---- Wrong format and unknown repositories ----

func TestNativeErrors(t *testing.T) {
	e := newEnv(t)
	e.repo("npm", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM})
	if body := e.want("GET", "/maven/my-project/npm/com/example/maven-metadata.xml", nil, 404); !strings.Contains(string(body), "is a NPM repository, not MAVEN") {
		t.Fatalf("wrong format: %s", body)
	}
	if body := e.want("GET", "/npm/my-project/missing/left-pad", nil, 404); !strings.Contains(string(body), "Repository missing isn't in project my-project") {
		t.Fatalf("unknown repository: %s", body)
	}
	// Remote and virtual repositories take no uploads.
	e.repo("virtual", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM, Mode: artifactregistrypb.Repository_VIRTUAL_REPOSITORY})
	if code, _, _ := e.do("PUT", "/npm/my-project/virtual/left-pad", npmPublishBody("left-pad", "1.0.0", "latest", []byte("x"))); code != 405 {
		t.Fatalf("publishing to a virtual repository: %d", code)
	}
	_ = durationpb.New
}
