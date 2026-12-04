package artifactregistry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	artifactregistry "cloud.google.com/go/artifactregistry/apiv1"
	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

const loc = "projects/my-project/locations/europe-west1"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

type env struct {
	t      *testing.T
	ctx    context.Context
	dir    string
	clock  *clock
	svc    *Service
	srv    *httptest.Server
	client *artifactregistry.Client
	host   string
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, ctx: context.Background(), dir: t.TempDir(), clock: &clock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}}
	e.open()
	t.Cleanup(e.close)
	return e
}

func (e *env) open() {
	svc, err := Open(e.dir, e.clock.now)
	if err != nil {
		e.t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		e.t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	c, err := artifactregistry.NewClient(e.ctx, option.WithEndpoint(srv.Listener.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		e.t.Fatal(err)
	}
	e.svc, e.srv, e.client, e.host = svc, srv, c, srv.Listener.Addr().String()
}

func (e *env) close() {
	if e.svc == nil {
		return
	}
	e.client.Close()
	e.srv.Close()
	e.svc.Close()
	e.svc = nil
}

func (e *env) repo(id string, r *artifactregistrypb.Repository) *artifactregistrypb.Repository {
	e.t.Helper()
	op, err := e.client.CreateRepository(e.ctx, &artifactregistrypb.CreateRepositoryRequest{Parent: loc, RepositoryId: id, Repository: r})
	if err != nil {
		e.t.Fatal(err)
	}
	got, err := op.Wait(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func (e *env) ref(image string) name.Reference {
	e.t.Helper()
	r, err := name.ParseReference(e.host+"/"+image, name.Insecure)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func registryCode(err error) string {
	var te *transport.Error
	if errors.As(err, &te) && len(te.Errors) > 0 {
		return string(te.Errors[0].Code)
	}
	return ""
}

func TestPushPull(t *testing.T) {
	e := newEnv(t)
	repo := e.repo("docker", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_DOCKER, Description: "app images"})
	if repo.RegistryUri != "europe-west1-docker.pkg.dev/my-project/docker" || repo.Mode != artifactregistrypb.Repository_STANDARD_REPOSITORY {
		t.Fatalf("created: %v", repo)
	}

	img, err := random.Image(2048, 3)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(e.ref("my-project/docker/team/api:v1"), img); err != nil {
		t.Fatal(err)
	}
	want, _ := img.Digest()
	got, err := remote.Image(e.ref("my-project/docker/team/api:v1"))
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := got.Digest(); d != want {
		t.Errorf("pulled %s, pushed %s", d, want)
	}
	// Layers come back byte for byte.
	wl, _ := img.Layers()
	gl, _ := got.Layers()
	for i := range wl {
		a, _ := wl[i].Compressed()
		b, _ := gl[i].Compressed()
		ab, _ := io.ReadAll(a)
		bb, _ := io.ReadAll(b)
		if !bytes.Equal(ab, bb) {
			t.Errorf("layer %d differs", i)
		}
	}
	if desc, err := remote.Head(e.ref("my-project/docker/team/api@" + want.String())); err != nil || desc.Digest != want {
		t.Errorf("head by digest: %v %v", desc, err)
	}

	// A multi-platform index, as docker buildx pushes.
	idx, err := random.Index(512, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(e.ref("my-project/docker/team/api:multi"), idx); err != nil {
		t.Fatal(err)
	}
	if tags, err := remote.List(e.ref("my-project/docker/team/api:v1").Context()); err != nil || strings.Join(tags, ",") != "multi,v1" {
		t.Errorf("tags: %v %v", tags, err)
	}

	// The API sees what was pushed.
	var images []*artifactregistrypb.DockerImage
	it := e.client.ListDockerImages(e.ctx, &artifactregistrypb.ListDockerImagesRequest{Parent: repo.Name})
	for {
		i, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		images = append(images, i)
	}
	if len(images) != 4 { // the image, the index and its two entries
		t.Fatalf("docker images: %d", len(images))
	}
	gi, err := e.client.GetDockerImage(e.ctx, &artifactregistrypb.GetDockerImageRequest{Name: repo.Name + "/dockerImages/team%2Fapi@" + want.String()})
	if err != nil || gi.Uri != "europe-west1-docker.pkg.dev/my-project/docker/team/api@"+want.String() || strings.Join(gi.Tags, ",") != "v1" || gi.ImageSizeBytes < 3*2048 {
		t.Errorf("docker image: %v %v", gi, err)
	}
	pkg := repo.Name + "/packages/team%2Fapi"
	if p, err := e.client.GetPackage(e.ctx, &artifactregistrypb.GetPackageRequest{Name: pkg}); err != nil || p.DisplayName != "team/api" {
		t.Errorf("package: %v %v", p, err)
	}
	if tag, err := e.client.GetTag(e.ctx, &artifactregistrypb.GetTagRequest{Name: pkg + "/tags/v1"}); err != nil || tag.Version != pkg+"/versions/"+want.String() {
		t.Errorf("tag: %v %v", tag, err)
	}
	// Tags made through the API are pullable.
	if _, err := e.client.CreateTag(e.ctx, &artifactregistrypb.CreateTagRequest{Parent: pkg, TagId: "stable",
		Tag: &artifactregistrypb.Tag{Version: pkg + "/versions/" + want.String()}}); err != nil {
		t.Fatal(err)
	}
	if desc, err := remote.Head(e.ref("my-project/docker/team/api:stable")); err != nil || desc.Digest != want {
		t.Errorf("API tag: %v %v", desc, err)
	}
	if err := remote.Write(e.ref("my-project/docker/web:v1"), img); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.CreateTag(e.ctx, &artifactregistrypb.CreateTagRequest{Parent: pkg, TagId: "web",
		Tag: &artifactregistrypb.Tag{Version: repo.Name + "/packages/web/versions/" + want.String()}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("tag pointing at another package's version: %v", err)
	}
	// Size counts each blob once: web:v1 shares team/api:v1's layers, so it
	// adds only its manifest.
	before := sizeOf(t, e, repo.Name)
	if err := remote.Write(e.ref("my-project/docker/web2:v1"), img); err != nil {
		t.Fatal(err)
	}
	m, _ := img.RawManifest()
	if after := sizeOf(t, e, repo.Name); after != before+int64(len(m)) || before < 3*2048 {
		t.Errorf("repository size: %d, then %d (manifest %d)", before, after, len(m))
	}

	// Images in local repositories map to the local registry; others, like
	// Google's public ones, don't.
	if got := e.svc.LocalImage("europe-west1-docker.pkg.dev/my-project/docker/team/api:v1", "localhost:9012"); got != "localhost:9012/my-project/docker/team/api:v1" {
		t.Errorf("local image: %s", got)
	}
	for _, other := range []string{"us-docker.pkg.dev/cloudrun/container/hello", "europe-west1-docker.pkg.dev/my-project/missing/app:1", "nginx:1.27"} {
		if got := e.svc.LocalImage(other, "localhost:9012"); got != other {
			t.Errorf("%s mapped to %s", other, got)
		}
	}

	// Everything survives a restart.
	e.close()
	e.open()
	if _, err := remote.Image(e.ref("my-project/docker/team/api:v1")); err != nil {
		t.Errorf("after a restart: %v", err)
	}
}

func TestRejected(t *testing.T) {
	e := newEnv(t)
	img, _ := random.Image(256, 1)
	if err := remote.Write(e.ref("my-project/missing/app:v1"), img); registryCode(err) != "NAME_UNKNOWN" {
		t.Errorf("push to a missing repository: %v", err)
	}
	e.repo("npm", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM})
	if err := remote.Write(e.ref("my-project/npm/app:v1"), img); registryCode(err) != "NAME_UNKNOWN" {
		t.Errorf("push to an npm repository: %v", err)
	}
	if _, err := e.client.CreateRepository(e.ctx, &artifactregistrypb.CreateRepositoryRequest{Parent: loc, RepositoryId: "npm",
		Repository: &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_NPM}}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("duplicate repository: %v", err)
	}

	e.repo("release", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_DOCKER,
		FormatConfig: &artifactregistrypb.Repository_DockerConfig{DockerConfig: &artifactregistrypb.Repository_DockerRepositoryConfig{ImmutableTags: true}}})
	if err := remote.Write(e.ref("my-project/release/app:v1"), img); err != nil {
		t.Fatal(err)
	}
	// The same manifest again under the same tag is fine (ggcr would skip
	// it, so this goes over HTTP).
	raw, err := remote.Get(e.ref("my-project/release/app:v1"))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPut, "http://"+e.host+"/v2/my-project/release/app/manifests/v1", bytes.NewReader(raw.Manifest))
	req.Header.Set("Content-Type", string(raw.MediaType))
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 201 {
		t.Errorf("pushing the same manifest again: %v %v", res, err)
	}
	other, _ := random.Image(256, 1)
	if err := remote.Write(e.ref("my-project/release/app:v1"), other); registryCode(err) != "TAG_INVALID" {
		t.Errorf("moving an immutable tag: %v", err)
	}

	// A manifest whose layers weren't pushed.
	base := "http://" + e.host + "/v2/my-project/release/app"
	d := "sha256:" + strings.Repeat("d", 64)
	body := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"` + d + `","size":2},"layers":[]}`
	req, _ = http.NewRequest(http.MethodPut, base+"/manifests/broken", strings.NewReader(body))
	req.Header.Set("Content-Type", ociManifest)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 400 {
		t.Errorf("manifest with an unknown blob: %v %v", res, err)
	}

	// An index whose entries weren't pushed.
	index := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"` + d + `","size":2}]}`
	req, _ = http.NewRequest(http.MethodPut, base+"/manifests/multi", strings.NewReader(index))
	req.Header.Set("Content-Type", ociIndex)
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 400 {
		t.Errorf("index with unknown entries: %d", res.StatusCode)
	}
	// A manifest pushed under a digest that isn't its own.
	req, _ = http.NewRequest(http.MethodPut, base+"/manifests/"+d, bytes.NewReader(raw.Manifest))
	req.Header.Set("Content-Type", string(raw.MediaType))
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 400 {
		t.Errorf("manifest under another digest: %d", res.StatusCode)
	}
	// Mounting a blob the project doesn't have starts an upload instead.
	if res, _ := http.Post(base+"/blobs/uploads/?mount="+d+"&from=my-project/other/app", "", nil); res.StatusCode != 202 {
		t.Errorf("mount of an unknown blob: %d", res.StatusCode)
	}

	// An upload whose bytes don't match its digest, and a chunk out of order.
	res, _ := http.Post(base+"/blobs/uploads/", "", nil)
	loc := res.Header.Get("Location")
	req, _ = http.NewRequest(http.MethodPut, "http://"+e.host+loc+"?digest="+d, strings.NewReader("hello"))
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 400 {
		t.Errorf("wrong digest: %d", res.StatusCode)
	}
	res, _ = http.Post(base+"/blobs/uploads/", "", nil)
	loc = res.Header.Get("Location")
	req, _ = http.NewRequest(http.MethodPatch, "http://"+e.host+loc, strings.NewReader("abc"))
	req.Header.Set("Content-Range", "5-7")
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != http.StatusRequestedRangeNotSatisfiable || res.Header.Get("Range") != "0-0" {
		t.Errorf("chunk out of order: %d %s", res.StatusCode, res.Header.Get("Range"))
	}
	// In order, chunks add up; a monolithic POST works too.
	for _, chunk := range []struct{ body, rng, want string }{{"abc", "0-2", "0-2"}, {"def", "3-5", "0-5"}} {
		req, _ = http.NewRequest(http.MethodPatch, "http://"+e.host+loc, strings.NewReader(chunk.body))
		req.Header.Set("Content-Range", chunk.rng)
		res, _ := http.DefaultClient.Do(req)
		if res.StatusCode != 202 || res.Header.Get("Range") != chunk.want {
			t.Errorf("chunk %s: %d %s", chunk.rng, res.StatusCode, res.Header.Get("Range"))
		}
	}
	sum := sha256.Sum256([]byte("abcdef"))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	req, _ = http.NewRequest(http.MethodPut, "http://"+e.host+loc+"?digest="+digest, nil)
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 201 || res.Header.Get("Docker-Content-Digest") != digest {
		t.Errorf("finish: %d", res.StatusCode)
	}
	res, _ = http.Get(base + "/blobs/" + digest)
	if b, _ := io.ReadAll(res.Body); string(b) != "abcdef" {
		t.Errorf("blob: %q", b)
	}
}

func TestDeleteAndCollect(t *testing.T) {
	e := newEnv(t)
	repo := e.repo("docker", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_DOCKER})
	img, _ := random.Image(512, 2)
	keep, _ := random.Image(512, 1)
	if err := remote.Write(e.ref("my-project/docker/app:v1"), img); err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(e.ref("my-project/docker/app:keep"), keep); err != nil {
		t.Fatal(err)
	}
	d, _ := img.Digest()
	layers, _ := img.Layers()
	ld, _ := layers[0].Digest()
	blob := e.svc.blobPath("my-project", ld.String())

	e.clock.mu.Lock()
	e.clock.t = e.clock.t.Add(blobGrace / 2)
	e.clock.mu.Unlock()
	version := repo.Name + "/packages/app/versions/" + d.String()
	if _, err := e.client.DeleteVersion(e.ctx, &artifactregistrypb.DeleteVersionRequest{Name: version}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("delete a tagged version: %v", err)
	}
	op, err := e.client.DeleteVersion(e.ctx, &artifactregistrypb.DeleteVersionRequest{Name: version, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Get(e.ref("my-project/docker/app:v1")); registryCode(err) != "MANIFEST_UNKNOWN" {
		t.Errorf("tag after delete: %v", err)
	}
	// Its layers stay for an hour, in case a push still needs them...
	if _, err := os.Stat(blob); err != nil {
		t.Errorf("collected within the grace period: %v", err)
	}
	// ...and go at the next deletion after that. The kept image's don't.
	e.clock.mu.Lock()
	e.clock.t = e.clock.t.Add(blobGrace + time.Second)
	e.clock.mu.Unlock()
	if err := e.client.DeleteTag(e.ctx, &artifactregistrypb.DeleteTagRequest{Name: repo.Name + "/packages/app/tags/missing"}); status.Code(err) != codes.NotFound {
		t.Errorf("delete a missing tag: %v", err)
	}
	req, _ := http.NewRequest(http.MethodDelete, "http://"+e.host+"/v2/my-project/docker/app/manifests/sha256:"+strings.Repeat("0", 64), nil)
	http.DefaultClient.Do(req)
	e.svc.mu.Lock()
	e.svc.collectLocked(e.svc.dbs["my-project"], "my-project")
	e.svc.mu.Unlock()
	if _, err := os.Stat(blob); !os.IsNotExist(err) {
		t.Errorf("a deleted image's layer is still stored: %v", err)
	}
	if _, err := remote.Image(e.ref("my-project/docker/app:keep")); err != nil {
		t.Fatal(err)
	}
	kl, _ := keep.Layers()
	r, _ := remote.Layer(e.ref("my-project/docker/app@" + mustDigest(kl[0]).String()).Context().Digest(mustDigest(kl[0]).String()))
	if rc, err := r.Compressed(); err != nil {
		t.Errorf("kept layer: %v", err)
	} else {
		rc.Close()
	}

	// Updating labels and description, then deleting the repository.
	upd, err := e.client.UpdateRepository(e.ctx, &artifactregistrypb.UpdateRepositoryRequest{
		Repository: &artifactregistrypb.Repository{Name: repo.Name, Description: "new", Labels: map[string]string{"team": "a"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description", "labels"}}})
	if err != nil || upd.Description != "new" || upd.Labels["team"] != "a" || upd.RegistryUri != repo.RegistryUri {
		t.Errorf("update: %v %v", upd, err)
	}
	dop, err := e.client.DeleteRepository(e.ctx, &artifactregistrypb.DeleteRepositoryRequest{Name: repo.Name})
	if err != nil {
		t.Fatal(err)
	}
	if err := dop.Wait(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Get(e.ref("my-project/docker/app:keep")); registryCode(err) != "NAME_UNKNOWN" {
		t.Errorf("pull after the repository is deleted: %v", err)
	}
	// A new repository with the same name starts empty.
	e.repo("docker", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_DOCKER})
	if _, err := remote.Get(e.ref("my-project/docker/app:keep")); registryCode(err) != "MANIFEST_UNKNOWN" {
		t.Errorf("an image from the deleted repository: %v", err)
	}
}

func sizeOf(t *testing.T, e *env, repo string) int64 {
	t.Helper()
	r, err := e.client.GetRepository(e.ctx, &artifactregistrypb.GetRepositoryRequest{Name: repo})
	if err != nil {
		t.Fatal(err)
	}
	return r.SizeBytes
}

func mustDigest(l v1.Layer) v1.Hash {
	d, _ := l.Digest()
	return d
}

func TestRESTAndIAM(t *testing.T) {
	e := newEnv(t)
	// Terraform creates over REST and polls the operation it gets back.
	res, err := http.Post("http://"+e.host+"/v1/"+loc+"/repositories?repositoryId=web", "application/json", strings.NewReader(`{"format":"DOCKER"}`))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("create: %v %v", res, err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	opName := between(string(b), `"name":"`, `"`)
	res, _ = http.Get("http://" + e.host + "/v1/" + opName)
	b, _ = io.ReadAll(res.Body)
	if !strings.Contains(string(b), `"done":true`) || !strings.Contains(string(b), "europe-west1-docker.pkg.dev/my-project/web") {
		t.Errorf("operation: %s", b)
	}
	repo := loc + "/repositories/web"
	body := `{"policy":{"bindings":[{"role":"roles/artifactregistry.reader","members":["serviceAccount:run@my-project.iam.gserviceaccount.com"]}]}}`
	res, _ = http.Post("http://"+e.host+"/v1/"+repo+":setIamPolicy", "application/json", strings.NewReader(body))
	res.Body.Close()
	res, _ = http.Get("http://" + e.host + "/v1/" + repo + ":getIamPolicy")
	b, _ = io.ReadAll(res.Body)
	if !strings.Contains(string(b), "artifactregistry.reader") {
		t.Errorf("policy: %s", b)
	}
	res, _ = http.Get("http://" + e.host + "/v2/")
	if res.StatusCode != 200 || res.Header.Get("Docker-Distribution-API-Version") != "registry/2.0" {
		t.Errorf("registry base: %d", res.StatusCode)
	}
}

func between(s, start, end string) string {
	_, rest, _ := strings.Cut(s, start)
	v, _, _ := strings.Cut(rest, end)
	return v
}
