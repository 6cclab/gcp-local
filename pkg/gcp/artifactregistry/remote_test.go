package artifactregistry

// Remote repositories against an httptest upstream, and virtual
// repositories over standard and remote ones.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
)

// upstream is a stand-in registry that counts the requests it answers.
type upstream struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func newUpstream(t *testing.T, routes map[string]func(w http.ResponseWriter, r *http.Request)) *upstream {
	u := &upstream{hits: map[string]int{}}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.hits[r.URL.Path]++
		u.mu.Unlock()
		if h, ok := routes[r.URL.Path]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) count(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits[path]
}

func body(s string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(s)) }
}

func remoteRepo(format artifactregistrypb.Repository_Format, uri string) *artifactregistrypb.Repository {
	cfg := &artifactregistrypb.RemoteRepositoryConfig{
		RemoteSource: &artifactregistrypb.RemoteRepositoryConfig_CommonRepository{
			CommonRepository: &artifactregistrypb.RemoteRepositoryConfig_CommonRemoteRepository{Uri: uri}}}
	return &artifactregistrypb.Repository{Format: format, Mode: artifactregistrypb.Repository_REMOTE_REPOSITORY,
		ModeConfig: &artifactregistrypb.Repository_RemoteRepositoryConfig{RemoteRepositoryConfig: cfg}}
}

func virtualRepo(format artifactregistrypb.Repository_Format, upstreams ...string) *artifactregistrypb.Repository {
	cfg := &artifactregistrypb.VirtualRepositoryConfig{}
	for i, name := range upstreams {
		// The first is the highest priority.
		cfg.UpstreamPolicies = append(cfg.UpstreamPolicies, &artifactregistrypb.UpstreamPolicy{
			Id: fmt.Sprintf("up-%d", i), Repository: repoPath(name), Priority: int32(100 - 10*i)})
	}
	return &artifactregistrypb.Repository{Format: format, Mode: artifactregistrypb.Repository_VIRTUAL_REPOSITORY,
		ModeConfig: &artifactregistrypb.Repository_VirtualRepositoryConfig{VirtualRepositoryConfig: cfg}}
}

func TestRemoteNPM(t *testing.T) {
	e := newEnv(t)
	var up *upstream
	up = newUpstream(t, map[string]func(http.ResponseWriter, *http.Request){
		"/left-pad": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"name":"left-pad","dist-tags":{"latest":"1.0.0"},"versions":{"1.0.0":{"name":"left-pad","version":"1.0.0","dist":{"tarball":%q}}}}`,
				up.URL+"/left-pad/-/left-pad-1.0.0.tgz")
		},
		"/left-pad/-/left-pad-1.0.0.tgz": body("upstream-tarball"),
	})
	e.repo("npmjs", remoteRepo(artifactregistrypb.Repository_NPM, up.URL))
	base := "/npm/my-project/npmjs/"

	// The packument comes from the upstream, with the tarball URL pointing here.
	var doc struct {
		Versions map[string]struct{ Dist struct{ Tarball string } }
	}
	if err := json.Unmarshal(e.want("GET", base+"left-pad", nil, 200), &doc); err != nil {
		t.Fatal(err)
	}
	tarball := doc.Versions["1.0.0"].Dist.Tarball
	if want := "http://" + e.host + "/npm/my-project/npmjs/left-pad/-/left-pad-1.0.0.tgz"; tarball != want {
		t.Fatalf("tarball URL %q, want %q", tarball, want)
	}
	if code, got, _ := doHTTP(t, "GET", tarball, nil); code != 200 || string(got) != "upstream-tarball" {
		t.Fatalf("tarball: %d %q", code, got)
	}

	// What it fetched is a package in the API, and is served from the cache.
	files := e.files("npmjs")
	if len(files) != 1 || files[0].FetchTime == nil {
		t.Fatalf("cached files: %v", files)
	}
	up.Close()
	e.want("GET", base+"left-pad/-/left-pad-1.0.0.tgz", nil, 200)
	e.want("GET", base+"left-pad", nil, 200) // an older copy beats none
	e.want("GET", base+"unknown", nil, 404)
	if up.count("/left-pad/-/left-pad-1.0.0.tgz") != 1 {
		t.Fatalf("the tarball was fetched %d times", up.count("/left-pad/-/left-pad-1.0.0.tgz"))
	}
	if code, _, _ := e.do("PUT", base+"left-pad", npmPublishBody("left-pad", "9.9.9", "latest", []byte("x"))); code != 405 {
		t.Fatalf("publishing to a remote repository: %d", code)
	}
}

func TestRemoteIndexExpires(t *testing.T) {
	e := newEnv(t)
	up := newUpstream(t, map[string]func(http.ResponseWriter, *http.Request){
		"/left-pad": body(`{"name":"left-pad","dist-tags":{},"versions":{"1.0.0":{"name":"left-pad","version":"1.0.0"}}}`),
	})
	e.repo("npmjs", remoteRepo(artifactregistrypb.Repository_NPM, up.URL))
	e.want("GET", "/npm/my-project/npmjs/left-pad", nil, 200)
	e.want("GET", "/npm/my-project/npmjs/left-pad", nil, 200)
	if up.count("/left-pad") != 1 {
		t.Fatalf("a fresh packument was fetched %d times", up.count("/left-pad"))
	}
	e.clock.mu.Lock()
	e.clock.t = e.clock.t.Add(metadataTTL + time.Minute)
	e.clock.mu.Unlock()
	e.want("GET", "/npm/my-project/npmjs/left-pad", nil, 200)
	if up.count("/left-pad") != 2 {
		t.Fatalf("an old packument was fetched %d times in all, want 2", up.count("/left-pad"))
	}
}

func TestRemoteMaven(t *testing.T) {
	e := newEnv(t)
	up := newUpstream(t, map[string]func(http.ResponseWriter, *http.Request){
		"/com/example/app/maven-metadata.xml":   body(`<metadata><versioning><versions><version>1.0</version></versions></versioning></metadata>`),
		"/com/example/app/1.0/app-1.0.jar":      body("upstream-jar"),
		"/com/example/app/1.0/app-1.0.jar.sha1": body("abc123"),
	})
	e.repo("central", remoteRepo(artifactregistrypb.Repository_MAVEN, up.URL))
	base := "/maven/my-project/central/com/example/app/"

	if md := string(e.want("GET", base+"maven-metadata.xml", nil, 200)); !strings.Contains(md, "<version>1.0</version>") {
		t.Fatalf("metadata: %s", md)
	}
	e.want("GET", base+"1.0/app-1.0.jar", nil, 200)
	e.want("GET", base+"1.0/app-1.0.jar", nil, 200)
	if up.count("/com/example/app/1.0/app-1.0.jar") != 1 {
		t.Fatalf("the jar was fetched %d times", up.count("/com/example/app/1.0/app-1.0.jar"))
	}
	// A cached file's checksum is computed here; one never fetched comes from upstream.
	sum := sha256.Sum256([]byte("upstream-jar"))
	if got := e.want("GET", base+"1.0/app-1.0.jar.sha256", nil, 200); string(got) != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha256: %s", got)
	}
	e.want("GET", base+"1.1/app-1.1.jar", nil, 404)
	if got := e.files("central"); len(got) != 1 {
		t.Fatalf("cached files: %v", got)
	}
}

func TestRemotePython(t *testing.T) {
	e := newEnv(t)
	sum := sha256.Sum256([]byte("upstream-sdist"))
	up := newUpstream(t, map[string]func(http.ResponseWriter, *http.Request){
		"/simple/requests/":          body(fmt.Sprintf(`<html><body><a href="../../files/requests-2.0.tar.gz#sha256=%s" data-requires-python="&gt;=3.8">requests-2.0.tar.gz</a></body></html>`, hex.EncodeToString(sum[:]))),
		"/files/requests-2.0.tar.gz": body("upstream-sdist"),
	})
	e.repo("pypi", remoteRepo(artifactregistrypb.Repository_PYTHON, up.URL))
	base := "/python/my-project/pypi/"

	page := string(e.want("GET", base+"simple/requests/", nil, 200))
	link := "http://" + e.host + "/python/my-project/pypi/packages/requests/requests-2.0.tar.gz#sha256=" + hex.EncodeToString(sum[:])
	if !strings.Contains(page, `href="`+link+`"`) || !strings.Contains(page, `data-requires-python="&gt;=3.8"`) {
		t.Fatalf("page: %s", page)
	}
	if got := e.want("GET", base+"packages/requests/requests-2.0.tar.gz", nil, 200); string(got) != "upstream-sdist" {
		t.Fatalf("file: %q", got)
	}
	e.want("GET", base+"packages/requests/requests-2.0.tar.gz", nil, 200)
	if up.count("/files/requests-2.0.tar.gz") != 1 {
		t.Fatalf("the file was fetched %d times", up.count("/files/requests-2.0.tar.gz"))
	}
	e.want("GET", base+"simple/missing/", nil, 404)
	if got := e.files("pypi"); len(got) != 1 || got[0].Name != repoPath("pypi")+"/files/requests:2.0:requests-2.0.tar.gz" {
		t.Fatalf("cached files: %v", got)
	}
}

func TestRemoteYum(t *testing.T) {
	e := newEnv(t)
	pkg := rpm("hello", "1.0", "1", "x86_64")
	up := newUpstream(t, map[string]func(http.ResponseWriter, *http.Request){
		"/repodata/repomd.xml":             body("<repomd/>"),
		"/Packages/hello-1.0-1.x86_64.rpm": func(w http.ResponseWriter, _ *http.Request) { w.Write(pkg) },
	})
	e.repo("mirror", remoteRepo(artifactregistrypb.Repository_YUM, up.URL))
	base := "/yum/projects/my-project/mirror/"
	e.want("GET", base+"repodata/repomd.xml", nil, 200)
	e.want("GET", base+"Packages/hello-1.0-1.x86_64.rpm", nil, 200)
	e.want("GET", base+"Packages/hello-1.0-1.x86_64.rpm", nil, 200)
	if up.count("/Packages/hello-1.0-1.x86_64.rpm") != 1 {
		t.Fatalf("the rpm was fetched %d times", up.count("/Packages/hello-1.0-1.x86_64.rpm"))
	}
	if got := e.versions(repoPath("mirror") + "/packages/hello"); len(got) != 1 {
		t.Fatalf("cached versions: %v", got)
	}
	e.want("GET", base+"Packages/missing.rpm", nil, 404)
}

func TestVirtualNPM(t *testing.T) {
	e := newEnv(t)
	e.repo("first", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM})
	e.repo("second", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM})
	e.want("PUT", "/npm/my-project/first/shared", npmPublishBody("shared", "1.0.0", "latest", []byte("from-first")), 200)
	e.want("PUT", "/npm/my-project/second/shared", npmPublishBody("shared", "1.0.0", "latest", []byte("from-second")), 200)
	e.want("PUT", "/npm/my-project/second/shared", npmPublishBody("shared", "1.1.0", "next", []byte("second-only")), 200)
	e.want("PUT", "/npm/my-project/second/other", npmPublishBody("other", "3.0.0", "latest", []byte("other")), 200)
	e.repo("all", virtualRepo(artifactregistrypb.Repository_NPM, "first", "second"))
	base := "/npm/my-project/all/"

	var doc struct {
		DistTags map[string]string `json:"dist-tags"`
		Versions map[string]any
	}
	json.Unmarshal(e.want("GET", base+"shared", nil, 200), &doc)
	if len(doc.Versions) != 2 || doc.DistTags["latest"] != "1.0.0" || doc.DistTags["next"] != "1.1.0" {
		t.Fatalf("merged packument: %+v", doc)
	}
	// The higher-priority upstream wins a version both have.
	if got := e.want("GET", base+"shared/-/shared-1.0.0.tgz", nil, 200); string(got) != "from-first" {
		t.Fatalf("shared 1.0.0: %q", got)
	}
	if got := e.want("GET", base+"shared/-/shared-1.1.0.tgz", nil, 200); string(got) != "second-only" {
		t.Fatalf("shared 1.1.0: %q", got)
	}
	e.want("GET", base+"other", nil, 200)
	e.want("GET", base+"missing", nil, 404)
	if len(e.files("all")) != 0 {
		t.Fatal("a virtual repository holds nothing itself")
	}
}

func TestVirtualMavenAndPython(t *testing.T) {
	e := newEnv(t)
	e.repo("a", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_MAVEN})
	e.repo("b", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_MAVEN})
	e.want("PUT", "/maven/my-project/a/com/example/app/1.0/app-1.0.jar", []byte("a-jar"), 201)
	e.want("PUT", "/maven/my-project/b/com/example/app/1.0/app-1.0.jar", []byte("b-jar"), 201)
	e.want("PUT", "/maven/my-project/b/com/example/app/2.0/app-2.0.jar", []byte("b-jar-2"), 201)
	e.repo("mvn", virtualRepo(artifactregistrypb.Repository_MAVEN, "a", "b"))
	if md := string(e.want("GET", "/maven/my-project/mvn/com/example/app/maven-metadata.xml", nil, 200)); !strings.Contains(md, "<version>1.0</version>") || !strings.Contains(md, "<release>2.0</release>") {
		t.Fatalf("merged metadata: %s", md)
	}
	if got := e.want("GET", "/maven/my-project/mvn/com/example/app/1.0/app-1.0.jar", nil, 200); string(got) != "a-jar" {
		t.Fatalf("jar: %q", got)
	}
	e.want("GET", "/maven/my-project/mvn/com/example/app/2.0/app-2.0.jar", nil, 200)

	e.repo("pa", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_PYTHON})
	e.repo("pb", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_PYTHON})
	b1, c1 := twineUpload("lib", "1.0", "lib-1.0.tar.gz", []byte("pa"))
	e.want("POST", "/python/my-project/pa/", b1, 200, "Content-Type", c1)
	b2, c2 := twineUpload("lib", "2.0", "lib-2.0.tar.gz", []byte("pb"))
	e.want("POST", "/python/my-project/pb/", b2, 200, "Content-Type", c2)
	e.repo("py", virtualRepo(artifactregistrypb.Repository_PYTHON, "pa", "pb"))
	page := string(e.want("GET", "/python/my-project/py/simple/lib/", nil, 200))
	if !strings.Contains(page, "lib-1.0.tar.gz") || !strings.Contains(page, "lib-2.0.tar.gz") {
		t.Fatalf("merged page: %s", page)
	}
	if got := e.want("GET", "/python/my-project/py/packages/lib/lib-2.0.tar.gz", nil, 200); string(got) != "pb" {
		t.Fatalf("file: %q", got)
	}
}

func TestVirtualOverRemote(t *testing.T) {
	e := newEnv(t)
	up := newUpstream(t, map[string]func(http.ResponseWriter, *http.Request){
		"/com/example/lib/1.0/lib-1.0.jar": body("upstream-jar"),
	})
	e.repo("local", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_MAVEN})
	e.repo("central", remoteRepo(artifactregistrypb.Repository_MAVEN, up.URL))
	e.repo("both", virtualRepo(artifactregistrypb.Repository_MAVEN, "local", "central"))
	e.want("PUT", "/maven/my-project/local/com/example/app/1.0/app-1.0.jar", []byte("mine"), 201)
	e.want("GET", "/maven/my-project/both/com/example/app/1.0/app-1.0.jar", nil, 200)
	if got := e.want("GET", "/maven/my-project/both/com/example/lib/1.0/lib-1.0.jar", nil, 200); string(got) != "upstream-jar" {
		t.Fatalf("jar through the virtual repository: %q", got)
	}
	if len(e.files("central")) != 1 {
		t.Fatal("the remote upstream didn't cache the file")
	}
}
