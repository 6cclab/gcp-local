package gcp

import (
	"context"
	"fmt"
	"strings"

	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/artifactregistry"
)

func runBuildImage(registry *artifactregistry.Service, host func() string) func(context.Context, string) (string, error) {
	return func(ctx context.Context, image string) (string, error) {
		parts := strings.SplitN(image, "/", 4)
		if len(parts) != 4 || host() == "" {
			return "", fmt.Errorf("source builds need an image in local Artifact Registry")
		}
		location, ok := strings.CutSuffix(parts[0], "-docker.pkg.dev")
		if !ok {
			return "", fmt.Errorf("invalid Artifact Registry image %q", image)
		}
		parent := "projects/" + parts[1] + "/locations/" + location
		_, err := registry.CreateRepository(ctx, &artifactregistrypb.CreateRepositoryRequest{
			Parent: parent, RepositoryId: parts[2],
			Repository: &artifactregistrypb.Repository{Format: artifactregistrypb.Repository_DOCKER},
		})
		if err != nil && status.Code(err) != codes.AlreadyExists {
			return "", err
		}
		mapped := registry.LocalImage(image, host())
		if mapped == image {
			return "", fmt.Errorf("image %q does not resolve to local Artifact Registry", image)
		}
		return mapped, nil
	}
}
