package ecr_test

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/ecr"

	"github.com/6cclab/stackyard/pkg/registry/registrytest"
)

func TestDockerLoginPushPull(t *testing.T) {
	docker := registrytest.Docker(t)
	_, edge, _ := start(t)
	c := sdk.NewFromConfig(edge.Config())
	repo := create(t, c, "team/docker")
	token, err := c.GetAuthorizationToken(t.Context(), &sdk.GetAuthorizationTokenInput{})
	if err != nil || len(token.AuthorizationData) != 1 {
		t.Fatalf("GetAuthorizationToken: %+v, %v", token, err)
	}
	data := token.AuthorizationData[0]
	decoded, err := base64.StdEncoding.DecodeString(aws.ToString(data.AuthorizationToken))
	if err != nil {
		t.Fatal(err)
	}
	user, password, ok := strings.Cut(string(decoded), ":")
	if !ok {
		t.Fatal("token has no password")
	}
	docker.Run([]byte(password+"\n"), "login", "--username", user, "--password-stdin", strings.TrimPrefix(aws.ToString(data.ProxyEndpoint), "http://"))
	ref := aws.ToString(repo.RepositoryUri) + ":v1"
	docker.Import(ref)
	imageID := docker.Run(nil, "image", "inspect", "--format", "{{.Id}}", ref)
	docker.Run(nil, "push", ref)
	docker.Run(nil, "image", "rm", ref)
	docker.Run(nil, "pull", ref)
	if got := docker.Run(nil, "image", "inspect", "--format", "{{.Id}}", ref); got != imageID {
		t.Fatalf("pulled %s, want %s", got, imageID)
	}
	images, err := c.DescribeImages(t.Context(), &sdk.DescribeImagesInput{RepositoryName: repo.RepositoryName})
	if err != nil || len(images.ImageDetails) != 1 || strings.Join(images.ImageDetails[0].ImageTags, ",") != "v1" {
		t.Fatalf("DescribeImages: %+v, %v", images, err)
	}
}
