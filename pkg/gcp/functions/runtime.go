package functions

import (
	"context"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

// RemoveImages deletes the function images of a project under stateDir, or
// of every project when project is "". `stackyard gcp reset` calls it.
func RemoveImages(ctx context.Context, rt containers.Runtime, stateDir, project string) (int, error) {
	return rt.RemoveImages(ctx, imagePrefix(local.StateKey(stateDir), project))
}
