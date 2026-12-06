package iamcheck

import "context"

// CheckArtifactImportSource applies the caller's Cloud Storage permissions
// to reads that Artifact Registry makes directly against the object store.
func (g *Guard) CheckArtifactImportSource(ctx context.Context, permission, bucket, object string) error {
	p := PrincipalFrom(ctx)
	if p.Admin {
		return nil
	}
	if g.opts.Bucket != nil {
		if ok, resource := g.storageAllowed(p, storageCheck{perm: permission, bucket: bucket, object: object}, nil); !ok {
			return denial(p, permission, resource).GRPC()
		}
	}
	return nil
}
