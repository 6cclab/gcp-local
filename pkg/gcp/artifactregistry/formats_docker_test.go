package artifactregistry

// The real tools, in their official images, against the registry: npm
// publish and npm install, and pip install. Skipped unless
// STACKYARD_DOCKER_TESTS=1.

import (
	"archive/zip"
	"bytes"
	"net"
	"net/http/httptest"
	"strings"
	"testing"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"

	"github.com/6cclab/stackyard/pkg/registry/registrytest"
)

// listenOnAll serves the environment's registry on every interface, so a
// container can reach it as host.docker.internal.
func listenOnAll(t *testing.T, e *env) (hostPort string) {
	t.Helper()
	h, err := e.svc.Handler()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return "host.docker.internal:" + port
}

func dockerRun(d *registrytest.DockerClient, image, script string) string {
	return d.Run(nil, "run", "--rm", "--add-host", "host.docker.internal:host-gateway", image, "sh", "-ec", script)
}

func TestDockerNPM(t *testing.T) {
	docker := registrytest.Docker(t)
	e := newEnv(t)
	e.repo("npm", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM})
	host := listenOnAll(t, e)
	registry := "http://" + host + "/npm/my-project/npm/"

	out := dockerRun(docker, "node:22-alpine", `
mkdir /pkg /app
cd /pkg
echo '{"name":"@acme/hello","version":"1.2.3","main":"index.js"}' > package.json
echo 'module.exports = 42' > index.js
echo '//`+host+`/npm/my-project/npm/:_authToken=local' > .npmrc
npm publish --registry `+registry+` >/dev/null
cd /app
echo '{"name":"app","version":"1.0.0"}' > package.json
npm install @acme/hello --registry `+registry+` --no-audit --no-fund >/dev/null
node -e 'console.log("answer=" + require("@acme/hello"))'
`)
	if !strings.Contains(out, "answer=42") {
		t.Fatalf("npm install: %s", out)
	}

	// What npm published is in the API.
	pkgs := e.packages("npm")
	if len(pkgs) != 1 || !strings.HasSuffix(pkgs[0], "/packages/@acme%2Fhello") {
		t.Fatalf("packages: %v", pkgs)
	}
	if vs := e.versions(pkgs[0]); len(vs) != 1 || !strings.HasSuffix(vs[0].Name, "/versions/1.2.3") || len(vs[0].RelatedTags) != 1 {
		t.Fatalf("versions: %v", vs)
	}
	if files := e.files("npm"); len(files) != 1 || !strings.HasSuffix(files[0].Name, "/files/@acme%2Fhello:1.2.3:hello-1.2.3.tgz") {
		t.Fatalf("files: %v", files)
	}

	// Deleted through the API, npm no longer finds it.
	e.deletePackage(pkgs[0])
	out = dockerRun(docker, "node:22-alpine", `cd /tmp && npm view @acme/hello --registry `+registry+` 2>&1 || true`)
	if !strings.Contains(out, "E404") {
		t.Fatalf("npm view after delete: %s", out)
	}
}

func wheel(name, version string) []byte {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	dist := name + "-" + version + ".dist-info/"
	for path, content := range map[string]string{
		name + "/__init__.py": "ANSWER = 42\n",
		dist + "METADATA":     "Metadata-Version: 2.1\nName: " + name + "\nVersion: " + version + "\n",
		dist + "WHEEL":        "Wheel-Version: 1.0\nGenerator: test\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
		dist + "RECORD":       "",
	} {
		w, _ := zw.Create(path)
		w.Write([]byte(content))
	}
	zw.Close()
	return b.Bytes()
}

func TestDockerPip(t *testing.T) {
	docker := registrytest.Docker(t)
	e := newEnv(t)
	e.repo("py", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_PYTHON})
	host := listenOnAll(t, e)

	body, ctype := twineUpload("hello_pkg", "1.0", "hello_pkg-1.0-py3-none-any.whl", wheel("hello_pkg", "1.0"))
	e.want("POST", "/python/my-project/py/", body, 200, "Content-Type", ctype)

	out := dockerRun(docker, "python:3.13-slim", `
pip install --disable-pip-version-check --no-cache-dir --index-url http://`+host+`/python/my-project/py/simple/ --trusted-host host.docker.internal hello-pkg >/dev/null
python -c 'import hello_pkg; print("answer=%d" % hello_pkg.ANSWER)'
`)
	if !strings.Contains(out, "answer=42") {
		t.Fatalf("pip install: %s", out)
	}
}
