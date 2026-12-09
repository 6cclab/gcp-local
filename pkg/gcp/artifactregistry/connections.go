package artifactregistry

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

const (
	downloadPermission = "artifactregistry.repositories.downloadArtifacts"
	uploadPermission   = "artifactregistry.repositories.uploadArtifacts"
	deletePermission   = "artifactregistry.repositories.deleteArtifacts"
)

// ObjectSource is the local Cloud Storage interface used by OS package imports.
type ObjectSource interface {
	ObjectNames(bucket, prefix string) ([]string, error)
	ReadObject(bucket, name string, generation int64) (io.ReadCloser, int64, error)
}

// Connections connects the registry to the local services and IAM guard.
type Connections struct {
	Storage       ObjectSource
	StorageAccess func(ctx context.Context, permission, bucket, object string) error
	Secret        func(ctx context.Context, member, version string) ([]byte, error)
	Authorize     func(*http.Request, string, string) (int, error)
	CleanupAudit  func([]CleanupEvent)
}

// SetConnections configures the registry before serving requests.
func (s *Service) SetConnections(c Connections) { s.connections = c }

func serviceAgent(project string) string {
	return "serviceAccount:service-" + gcplocal.ProjectNumber(project) + "@gcp-sa-artifactregistry.iam.gserviceaccount.com"
}

func (s *Service) allowed(w http.ResponseWriter, r *http.Request, permission, resource string) bool {
	if s.connections.Authorize != nil {
		if code, err := s.connections.Authorize(r, permission, resource); err != nil {
			if code == http.StatusUnauthorized {
				challenge := `Bearer realm="gcp-local"`
				if strings.HasPrefix(r.URL.Path, "/v2") {
					w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
					challenge = `Basic realm="gcp-local"`
				}
				w.Header().Set("WWW-Authenticate", challenge)
			}
			plain(w, code, err.Error())
			return false
		}
	}
	return true
}
