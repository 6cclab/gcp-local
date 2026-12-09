package artifactregistry

import (
	"net"
	"testing"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"

	"github.com/6cclab/stackyard/pkg/registry/registrytest"
)

func TestDockerPushPull(t *testing.T) {
	docker := registrytest.Docker(t)
	e := newEnv(t)
	e.repo("docker", &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_DOCKER})
	_, port, err := net.SplitHostPort(e.host)
	if err != nil {
		t.Fatal(err)
	}
	ref := "localhost:" + port + "/my-project/docker/app:v1"
	docker.Import(ref)
	id := docker.Run(nil, "image", "inspect", "--format", "{{.Id}}", ref)
	docker.Run(nil, "push", ref)
	docker.Run(nil, "image", "rm", ref)
	docker.Run(nil, "pull", ref)
	if got := docker.Run(nil, "image", "inspect", "--format", "{{.Id}}", ref); got != id {
		t.Fatalf("pulled %s, want %s", got, id)
	}
}
