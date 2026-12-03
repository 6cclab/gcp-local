package functions

import (
	"context"

	"local-stack/pkg/containers"
	"local-stack/pkg/localstack"
)

// RemoveImages deletes the function images of a project under stateDir, or
// of every project when project is "". `local-stack reset` calls it.
func RemoveImages(ctx context.Context, rt containers.Runtime, stateDir, project string) (int, error) {
	return rt.RemoveImages(ctx, imagePrefix(localstack.StateKey(stateDir), project))
}
