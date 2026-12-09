package artifactregistry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	dockerregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

func TestDockerPullThrough(t *testing.T) {
	e := newEnv(t)
	registry := dockerregistry.New()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "registry-user" || p != "registry-pass" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		registry.ServeHTTP(w, r)
	}))
	defer up.Close()
	image, err := mutate.AppendLayers(empty.Image, static.NewLayer([]byte("layer content"), types.OCILayer))
	if err != nil {
		t.Fatal(err)
	}
	upRef, err := name.ParseReference(strings.TrimPrefix(up.URL, "http://")+"/team/app:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(upRef, image, remote.WithAuth(&authn.Basic{Username: "registry-user", Password: "registry-pass"})); err != nil {
		t.Fatal(err)
	}

	const secret = "projects/my-project/secrets/registry/versions/1"
	e.svc.SetConnections(Connections{Secret: func(_ context.Context, member, version string) ([]byte, error) {
		if member != serviceAgent("my-project") || version != secret {
			return nil, fmt.Errorf("unexpected secret request %s by %s", version, member)
		}
		return []byte("registry-pass"), nil
	}})
	spec := remoteRepo(artifactregistrypb.Repository_DOCKER, up.URL)
	cfg := spec.GetRemoteRepositoryConfig()
	cfg.RemoteSource = &artifactregistrypb.RemoteRepositoryConfig_DockerRepository_{
		DockerRepository: &artifactregistrypb.RemoteRepositoryConfig_DockerRepository{
			Upstream: &artifactregistrypb.RemoteRepositoryConfig_DockerRepository_CustomRepository_{
				CustomRepository: &artifactregistrypb.RemoteRepositoryConfig_DockerRepository_CustomRepository{Uri: up.URL},
			},
		},
	}
	cfg.UpstreamCredentials = &artifactregistrypb.RemoteRepositoryConfig_UpstreamCredentials{
		Credentials: &artifactregistrypb.RemoteRepositoryConfig_UpstreamCredentials_UsernamePasswordCredentials_{
			UsernamePasswordCredentials: &artifactregistrypb.RemoteRepositoryConfig_UpstreamCredentials_UsernamePasswordCredentials{
				Username: "registry-user", PasswordSecretVersion: secret,
			},
		},
	}
	e.repo("remote", spec)
	e.repo("local", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_DOCKER})
	e.repo("virtual", virtualRepo(artifactregistrypb.Repository_DOCKER, "local", "remote"))
	for _, repo := range []string{"remote", "virtual"} {
		ref := "us-central1-docker.pkg.dev/my-project/" + repo + "/team/app:v1"
		if got, want := e.svc.LocalImage(ref, e.host), e.host+"/my-project/"+repo+"/team/app:v1"; got != want {
			t.Fatalf("local image %s: %s, want %s", ref, got, want)
		}
	}

	pull := func(ref string, want []byte) {
		t.Helper()
		pulled, err := remote.Image(e.ref("my-project/" + ref))
		if err != nil {
			t.Fatal(err)
		}
		layers, err := pulled.Layers()
		if err != nil || len(layers) != 1 {
			t.Fatalf("layers: %v, %v", layers, err)
		}
		r, err := layers[0].Compressed()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("layer = %q, %v, want %q", got, err, want)
		}
	}
	pull("remote/team/app:v1", []byte("layer content"))
	up.Close()
	pull("virtual/team/app:v1", []byte("layer content"))
	other, err := mutate.AppendLayers(empty.Image, static.NewLayer([]byte("preferred"), types.OCILayer))
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(e.ref("my-project/local/team/app:v1"), other); err != nil {
		t.Fatal(err)
	}
	pull("virtual/team/app:v1", []byte("preferred"))
}

func TestAptSigningPersists(t *testing.T) {
	e := newEnv(t)
	e.repo("signed", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_APT})
	dist := "/apt/projects/my-project/dists/signed/"
	key := e.want("GET", aptKeyPath, nil, 200)
	keyring, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(key))
	if err != nil {
		t.Fatal(err)
	}
	verify := func() {
		t.Helper()
		release := e.want("GET", dist+"Release", nil, 200)
		signed := e.want("GET", dist+"InRelease", nil, 200)
		block, _ := clearsign.Decode(signed)
		if block == nil || !bytes.Equal(block.Plaintext, release) {
			t.Fatalf("InRelease does not contain Release: %q", signed)
		}
		config := &packet.Config{Time: e.clock.now}
		if _, err := block.VerifySignature(keyring, config); err != nil {
			t.Fatal(err)
		}
		detached := e.want("GET", dist+"Release.gpg", nil, 200)
		if _, err := openpgp.CheckArmoredDetachedSignature(keyring, bytes.NewReader(release), bytes.NewReader(detached), config); err != nil {
			t.Fatal(err)
		}
	}
	verify()
	e.close()
	e.open()
	e.step(time.Hour)
	verify()
	if got := e.want("GET", aptKeyPath, nil, 200); !bytes.Equal(got, key) {
		t.Fatal("signing key changed across restart")
	}
}

func TestRemoteAptPullThrough(t *testing.T) {
	e := newEnv(t)
	debBytes := deb("hello", "1.0-1", "amd64")
	up := newUpstream(t, map[string]func(http.ResponseWriter, *http.Request){
		"/dists/stable/Release":                    body("Suite: stable\n"),
		"/dists/stable/main/binary-amd64/Packages": body("Package: hello\nFilename: pool/hello_1.0-1_amd64.deb\n"),
		"/pool/hello_1.0-1_amd64.deb":              body(string(debBytes)),
	})
	e.repo("debian", remoteRepo(artifactregistrypb.Repository_APT, up.URL))
	base := "/apt/remote/my-project/debian"
	e.want("GET", base+"/dists/stable/Release", nil, 200)
	e.want("GET", base+"/dists/stable/main/binary-amd64/Packages", nil, 200)
	upPath := "/pool/hello_1.0-1_amd64.deb"
	for i := 0; i < 2; i++ {
		if got := e.want("GET", base+upPath, nil, 200); !bytes.Equal(got, debBytes) {
			t.Fatal("unexpected apt payload")
		}
	}
	if f := e.files("debian"); len(f) != 1 || f[0].FetchTime == nil || up.count(upPath) != 1 {
		t.Fatalf("cached apt files: %v, upstream hits %d", f, up.count(upPath))
	}
}

func TestYumImportFromStorage(t *testing.T) {
	e := newEnv(t)
	store, err := storage.Open(t.TempDir(), e.clock.now)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const bucket = "yum-artifacts"
	if err := store.EnsureBucket("my-project", bucket, "US"); err != nil {
		t.Fatal(err)
	}
	rpmBytes := rpm("hello", "1", "2", "x86_64")
	for object, data := range map[string][]byte{
		"imports/sub/hello.rpm": rpmBytes, "imports/invalid.rpm": []byte("invalid"), "ignore.txt": []byte("ignore"),
	} {
		if err := store.WriteObject(bucket, object, "application/octet-stream", bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	e.svc.SetConnections(Connections{Storage: store})
	e.repo("yum", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_YUM})
	op, err := e.client.ImportYumArtifacts(e.ctx, &artifactregistrypb.ImportYumArtifactsRequest{
		Parent: repoPath("yum"),
		Source: &artifactregistrypb.ImportYumArtifactsRequest_GcsSource{GcsSource: &artifactregistrypb.ImportYumArtifactsGcsSource{
			Uris: []string{"gs://" + bucket + "/imports/**/*.rpm"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := op.Wait(e.ctx)
	if err != nil || len(res.GetYumArtifacts()) != 1 || len(res.GetErrors()) != 1 ||
		res.GetErrors()[0].GetGcsSource().GetUris()[0] != "gs://yum-artifacts/imports/invalid.rpm" {
		t.Fatalf("import: %v, %v", res, err)
	}
	if data := e.want("GET", "/yum/projects/my-project/yum/Packages/hello-1-2.x86_64.rpm", nil, 200); !bytes.Equal(data, rpmBytes) {
		t.Fatal("yum download differs from Storage object")
	}
}

func TestGenericMediaRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.repo("generic", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_GENERIC})
	path := "/upload/v1/" + repoPath("generic") + "/genericArtifacts:create?packageId=assets&versionId=1.0&filename=payload.bin"
	payload := []byte{0, 17, 255}
	raw := e.want("POST", path, payload, 200, "Content-Type", "application/octet-stream")
	var wrapper struct{ Operation json.RawMessage }
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		t.Fatal(err)
	}
	op := &longrunningpb.Operation{}
	if err := protojson.Unmarshal(wrapper.Operation, op); err != nil || !op.GetDone() || op.GetName() == "" {
		t.Fatalf("upload operation: %s, %v", raw, err)
	}
	e.want("POST", path, payload, 409)
	files := e.files("generic")
	if len(files) != 1 {
		t.Fatalf("files: %v", files)
	}
	if data := e.want("GET", "/download/v1/"+files[0].GetName()+":download?alt=media", nil, 200); !bytes.Equal(data, payload) {
		t.Fatal("download differs from upload")
	}
}

func TestKFPHostRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.repo("pipelines", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_KFP})
	base := "/v1/" + repoPath("pipelines")
	spec := []byte("pipelineInfo:\n  name: hello-world\n")
	var form bytes.Buffer
	m := multipart.NewWriter(&form)
	if err := m.WriteField("tags", "latest,v1"); err != nil {
		t.Fatal(err)
	}
	f, err := m.CreateFormFile("content", "pipeline_spec.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(spec); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	key := "hello-world/sha256:" + shaHex(spec)
	if got := string(e.want("POST", base, form.Bytes(), 200, "Content-Type", m.FormDataContentType())); got != key {
		t.Fatalf("upload key %q, want %q", got, key)
	}
	for _, tail := range []string{key, "hello-world/latest", "packages/hello-world/tags/v1:download"} {
		if data := e.want("GET", base+"/"+tail, nil, 200); !bytes.Equal(data, spec) {
			t.Fatalf("pipeline download %s differs from upload", tail)
		}
	}
	pkg := repoPath("pipelines") + "/packages/hello-world"
	if tags, err := e.client.GetTag(e.ctx, &artifactregistrypb.GetTagRequest{Name: pkg + "/tags/v1"}); err != nil || !strings.Contains(tags.GetVersion(), "sha256:") {
		t.Fatalf("stored tag: %v, %v", tags, err)
	}
}

func TestCleanupOldUntaggedDryRun(t *testing.T) {
	e := newEnv(t)
	var audit []CleanupEvent
	e.svc.SetConnections(Connections{CleanupAudit: func(events []CleanupEvent) { audit = append(audit, events...) }})
	e.repo("cleanup", &artifactregistrypb.Repository{
		Format: artifactregistrypb.Repository_GENERIC, CleanupPolicyDryRun: true,
		CleanupPolicies: map[string]*artifactregistrypb.CleanupPolicy{
			"delete-old": {Action: artifactregistrypb.CleanupPolicy_DELETE, ConditionType: &artifactregistrypb.CleanupPolicy_Condition{
				Condition: &artifactregistrypb.CleanupPolicyCondition{TagState: artifactregistrypb.CleanupPolicyCondition_UNTAGGED.Enum(), OlderThan: days(1)},
			}},
		},
	})
	base := "/upload/v1/" + repoPath("cleanup") + "/genericArtifacts:create?packageId=app&filename=bin&versionId="
	e.want("POST", base+"v1", []byte("old"), 200)
	e.want("POST", base+"v2", []byte("tagged"), 200)
	pkg := repoPath("cleanup") + "/packages/app"
	_, err := e.client.CreateTag(e.ctx, &artifactregistrypb.CreateTagRequest{Parent: pkg, TagId: "stable",
		Tag: &artifactregistrypb.Tag{Version: pkg + "/versions/v2"}})
	if err != nil {
		t.Fatal(err)
	}
	e.step(48 * time.Hour)
	e.want("POST", base+"v3", []byte("new"), 200)
	e.tick()
	if got := e.versionIDs(pkg); !reflect.DeepEqual(got, []string{"v1", "v2", "v3"}) ||
		len(audit) != 1 || audit[0].Version != pkg+"/versions/v1" || !audit[0].DryRun || !audit[0].Time.Equal(e.clock.now()) {
		t.Fatalf("dry run versions %v, audit %+v", got, audit)
	}
	if _, err := e.client.UpdateRepository(e.ctx, &artifactregistrypb.UpdateRepositoryRequest{
		Repository: &artifactregistrypb.Repository{Name: repoPath("cleanup")},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"cleanup_policy_dry_run"}},
	}); err != nil {
		t.Fatal(err)
	}
	e.step(24 * time.Hour)
	e.tick()
	if got := e.versionIDs(pkg); !reflect.DeepEqual(got, []string{"v2", "v3"}) {
		t.Fatalf("cleanup versions %v", got)
	}
}
