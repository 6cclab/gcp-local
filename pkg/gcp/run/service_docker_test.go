package run

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/run/apiv2/runpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/artifactregistry"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/oidc"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
)

func TestDockerSidecarSecretTrafficAndInvoker(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Docker tests")
	}
	ctx := context.Background()
	dir := t.TempDir()
	secrets, err := secretmanager.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer secrets.Close()
	secret, err := secrets.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
		Parent: "projects/my-project", SecretId: "answer",
		Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = secrets.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: secret.Name, Payload: &secretmanagerpb.SecretPayload{Data: []byte("secret-answer")}})
	if err != nil {
		t.Fatal(err)
	}
	guard := iamcheck.New(iamcheck.Options{StateDir: dir})
	defer guard.Close()
	var draw atomic.Int32
	signer, err := oidc.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	s, err := Open(dir, Options{
		BaseURL: "http://" + server.Listener.Addr().String(), Runtime: &containers.Docker{}, Secrets: secrets,
		Invoker: guard, IDTokens: signer, Random: func() int { return int(draw.Load()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	server.Config.Handler, err = s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server.Start()
	defer server.Close()
	e := &env{t: t, svc: s}

	container := &runpb.Container{
		Name: "web", Image: "node:22-alpine", DependsOn: []string{"helper"},
		Ports:        []*runpb.ContainerPort{{Name: "http1", ContainerPort: 8080}},
		Command:      []string{"node", "-e"},
		VolumeMounts: []*runpb.VolumeMount{{Name: "secret", MountPath: "/secrets"}},
		StartupProbe: dockerHTTPProbe(8080),
	}
	contents := func(version string) []string {
		return []string{fmt.Sprintf(`const secret = require("fs").readFileSync("/secrets/answer", "utf8");
const http = require("http");
http.createServer(async (_, res) => {
  const reply = await fetch("http://127.0.0.1:8081");
  res.end(await reply.text() + secret + " %s");
}).listen(8080, "0.0.0.0");`, version)}
	}
	container.Args = contents("one")
	svc := &runpb.Service{Template: &runpb.RevisionTemplate{
		Containers: []*runpb.Container{container, {
			Name: "helper", Image: "node:22-alpine", Command: []string{"node", "-e"},
			Args:         []string{"require(\"http\").createServer((_, res) => res.end(\"sidecar \")).listen(8081, \"0.0.0.0\");"},
			StartupProbe: dockerHTTPProbe(8081),
		}},
		Volumes: []*runpb.Volume{{Name: "secret", VolumeType: &runpb.Volume_Secret{Secret: &runpb.SecretVolumeSource{
			Secret: "answer", Items: []*runpb.VersionToPath{{Path: "answer", Version: "latest", Mode: 0440}},
		}}}},
	}}
	op, err := s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: "web", Service: svc})
	if err != nil {
		t.Fatal(err)
	}
	if op := e.wait(op.Name); op.GetError() != nil {
		t.Fatal(op.GetError())
	}
	name := parent + "/services/web"
	got, err := s.GetService(ctx, &runpb.GetServiceRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	got.Template.Containers[0].Args = contents("two")
	got.Traffic = []*runpb.TrafficTarget{{Type: byRevision, Revision: shortRevision(got.LatestReadyRevision), Percent: 50, Tag: "first"}, {Type: latest, Percent: 50}}
	op, err = s.UpdateService(ctx, &runpb.UpdateServiceRequest{Service: got})
	if err != nil {
		t.Fatal(err)
	}
	if op := e.wait(op.Name); op.GetError() != nil {
		t.Fatal(op.GetError())
	}

	const email = "caller@my-project.iam.gserviceaccount.com"
	token := signer.IDToken(email, got.Uri, s.opts.Now())
	request := func(token string, code int, want string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, got.Uri, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		client := *server.Client()
		client.Timeout = 10 * time.Second
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != code || !strings.Contains(string(body), want) {
			t.Fatalf("invoke: %d, %q, want %d, %q", res.StatusCode, body, code, want)
		}
	}
	request(token, 403, "does not have permission")
	_, err = s.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: name, Policy: &iampb.Policy{
		Bindings: []*iampb.Binding{{Role: "roles/run.invoker", Members: []string{"serviceAccount:" + email}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, choice := range []struct {
		draw    int32
		version string
	}{{0, "one"}, {50, "two"}, {49, "one"}, {99, "two"}} {
		draw.Store(choice.draw)
		request(token, 200, "sidecar secret-answer "+choice.version)
	}
}

func dockerHTTPProbe(port int32) *runpb.Probe {
	return &runpb.Probe{PeriodSeconds: 1, FailureThreshold: 5,
		ProbeType: &runpb.Probe_HttpGet{HttpGet: &runpb.HTTPGetAction{Port: port}}}
}

func TestDockerSourceDeployment(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("set STACKYARD_DOCKER_TESTS=1 to run Docker tests")
	}
	ctx := context.Background()
	dir := t.TempDir()
	store, err := storage.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.EnsureBucket("my-project", "run-build-sources", "EUROPE-WEST1"); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	dockerfile, err := z.Create("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(dockerfile, `FROM node:22-alpine
CMD ["node", "-e", "require('http').createServer((_, res) => res.end('built from source')).listen(8080, '0.0.0.0')"]`)
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteObject("run-build-sources", "app.zip", "application/zip", &archive); err != nil {
		t.Fatal(err)
	}
	registry, err := artifactregistry.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	registryHandler, err := registry.Handler()
	if err != nil {
		t.Fatal(err)
	}
	registryHTTP := httptest.NewServer(registryHandler)
	defer registryHTTP.Close()
	_, err = registry.CreateRepository(ctx, &artifactregistrypb.CreateRepositoryRequest{
		Parent: parent, RepositoryId: "source",
		Repository: &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_DOCKER},
	})
	if err != nil {
		t.Fatal(err)
	}
	localImage := func(image string) string {
		return registry.LocalImage(image, strings.TrimPrefix(registryHTTP.URL, "http://"))
	}
	server := httptest.NewUnstartedServer(nil)
	s, err := Open(dir, Options{
		BaseURL: "http://" + server.Listener.Addr().String(), Runtime: &containers.Docker{},
		ReadSource: store.ReadObject, Images: localImage,
		PrepareBuildImage: func(_ context.Context, image string) (string, error) { return localImage(image), nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	server.Config.Handler, err = s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	server.Start()
	defer server.Close()

	image := "europe-west1-docker.pkg.dev/my-project/source/app:latest"
	res, err := server.Client().Post(server.URL+"/v2/"+parent+"/builds:submit", "application/json",
		strings.NewReader(fmt.Sprintf(`{"storageSource":{"bucket":"run-build-sources","object":"app.zip"},"imageUri":%q,"dockerBuild":{}}`, image)))
	if err != nil {
		t.Fatal(err)
	}
	var accepted struct {
		BuildOperation struct{ Name string }
	}
	err = json.NewDecoder(res.Body).Decode(&accepted)
	res.Body.Close()
	if err != nil || res.StatusCode != 200 || accepted.BuildOperation.Name == "" {
		t.Fatalf("submit build: %d, %+v, %v", res.StatusCode, accepted, err)
	}
	s.wg.Wait()
	poll := httptest.NewRecorder()
	s.BuildHandler().ServeHTTP(poll, httptest.NewRequest(http.MethodGet, "/v1/"+accepted.BuildOperation.Name, nil))
	var completed struct {
		Done     bool
		Response struct {
			Results struct{ Images []struct{ Digest string } }
		}
	}
	if err := json.Unmarshal(poll.Body.Bytes(), &completed); err != nil || !completed.Done || len(completed.Response.Results.Images) != 1 {
		t.Fatalf("poll build: %d %s", poll.Code, poll.Body.String())
	}
	svc := webService(strings.TrimSuffix(image, ":latest") + "@" + completed.Response.Results.Images[0].Digest)
	svc.Template.Containers[0].StartupProbe = dockerHTTPProbe(8080)
	op, err := s.CreateService(ctx, &runpb.CreateServiceRequest{Parent: parent, ServiceId: "source", Service: svc})
	if err != nil {
		t.Fatal(err)
	}
	if got := (&env{t: t, svc: s}).wait(op.Name); got.GetError() != nil {
		t.Fatal(got.GetError())
	}
	res, err = server.Client().Get(server.URL + "/my-project/europe-west1/source")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(body) != "built from source" {
		t.Fatalf("source invocation: %d %s", res.StatusCode, body)
	}
}
