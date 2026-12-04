package functions

import (
	"context"

	"gcp-local/pkg/containers"
	"gcp-local/pkg/gcplocal"
)

// RemoveImages deletes the function images of a project under stateDir, or
// of every project when project is "". `gcp-local reset` calls it.
func RemoveImages(ctx context.Context, rt containers.Runtime, stateDir, project string) (int, error) {
	return rt.RemoveImages(ctx, imagePrefix(gcplocal.StateKey(stateDir), project))
}
