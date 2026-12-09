package artifactregistry

import (
	"cloud.google.com/go/artifactregistry/apiv1/artifactregistrypb"
	"database/sql"
	"github.com/6cclab/stackyard/pkg/registry"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"net/http"
)

func (s *Service) dockerRegistry() *registry.Handler {
	return &registry.Handler{
		Lock:            &s.mu,
		DB:              s.db,
		Now:             s.now,
		BlobDir:         s.blobDir,
		InvalidName:     "Use PROJECT_ID/REPOSITORY/IMAGE, as after LOCATION-docker.pkg.dev/ in Google Cloud.",
		CatalogError:    "gcp-local lists images through the Artifact Registry API, not the catalog.",
		BlobDeleteError: "Blobs are deleted with their images, through the Artifact Registry API.",
		RestartName:     "gcp-local",
		Resolve: func(path registry.Path, _ *http.Request) (registry.Repository, error) {
			p, ok := parseRegistryName(path)
			if !ok {
				return registry.Repository{}, registry.InvalidName
			}
			n, err := s.dockerRepo(p)
			if err != nil {
				return registry.Repository{}, status.Convert(err).Err()
			}
			return registry.Repository{Scope: p.Project, Key: n.String(), Image: p.Image}, nil
		},
		CheckTag: func(db *sql.DB, repo registry.Repository, tag, digest string) error {
			n, err := parseRepo(repo.Key)
			if err != nil {
				return err
			}
			if err := s.checkTagLocked(db, n, repo.Image, tag, digest); err != nil {
				return &registry.Error{Status: http.StatusBadRequest, Code: "TAG_INVALID", Message: status.Convert(err).Message()}
			}
			return nil
		},
		DeleteManifest: func(db *sql.DB, repo registry.Repository, digest string) error {
			n, err := parseRepo(repo.Key)
			if err != nil {
				return err
			}
			return s.deleteManifestLocked(db, n, repo.Image, digest)
		},
		ErrorMessage: func(err error) string {
			return status.Convert(err).Message()
		},
	}
}

// dockerRepo finds the standard Docker repository a registry path names. In
// Google Cloud the location is in the host name; locally the repository is
// found by project and ID.
func (s *Service) dockerRepo(p registryPath) (repoName, error) {
	db, err := s.db(p.Project)
	if err != nil {
		return repoName{}, err
	}
	rows, err := db.Query(`SELECT spec FROM ar_repositories WHERE name LIKE ?`, "projects/"+p.Project+"/locations/%/repositories/"+p.Repo)
	if err != nil {
		return repoName{}, err
	}
	defer rows.Close()
	var found []*artifactregistrypb.Repository
	for rows.Next() {
		var spec string
		rows.Scan(&spec)
		repo := &artifactregistrypb.Repository{}
		if err := protojsonUnmarshal(spec, repo); err == nil {
			found = append(found, repo)
		}
	}
	switch len(found) {
	case 0:
		return repoName{}, status.Errorf(codes.NotFound, "Repository %s isn't in project %s: create it first (format DOCKER).", p.Repo, p.Project)
	case 1:
	default:
		return repoName{}, status.Errorf(codes.NotFound, "Project %s has a repository %s in more than one location; gcp-local can't tell which one you mean.", p.Project, p.Repo)
	}
	repo := found[0]
	if repo.Format != artifactregistrypb.Repository_DOCKER {
		return repoName{}, status.Errorf(codes.NotFound, "Repository %s is a %s repository, not DOCKER.", p.Repo, repo.Format)
	}
	if repo.Mode != artifactregistrypb.Repository_STANDARD_REPOSITORY {
		return repoName{}, status.Errorf(codes.NotFound, "Repository %s is a %s: gcp-local's registry serves standard repositories only.", p.Repo, repo.Mode)
	}
	return parseRepo(repo.Name)
}
