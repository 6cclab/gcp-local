package artifactregistry

// The rules Artifact Registry applies, as pure functions: names, image
// references, manifests, and how GCP image URIs map to the local registry.

import (
	"github.com/6cclab/stackyard/pkg/registry"
	"net/url"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var (
	locationPattern = regexp.MustCompile(`^[a-z]+(-[a-z]+)*[0-9]*$`)
	repoIDPattern   = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// imagePattern is a Docker repository path inside an Artifact Registry
	// repository: lowercase components separated by /.
	imagePattern  = registry.NamePattern
	tagPattern    = registry.TagPattern
	digestPattern = registry.DigestPattern
	// arHost is an Artifact Registry Docker host: LOCATION-docker.pkg.dev.
	arHost = regexp.MustCompile(`^([a-z]+(?:-[a-z]+)*[0-9]*)-docker\.pkg\.dev$`)
)

// repoName is a parsed projects/P/locations/L/repositories/R.
type repoName struct{ Project, Location, ID string }

func (r repoName) String() string {
	return "projects/" + r.Project + "/locations/" + r.Location + "/repositories/" + r.ID
}

// host is the repository's Docker host in Google Cloud.
func (r repoName) host() string { return r.Location + "-docker.pkg.dev" }

func parseLocation(parent string) (project, location string, err error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || gcplocal.ValidateProjectID(p[1]) != nil || !locationPattern.MatchString(p[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/LOCATION.", parent)
	}
	return p[1], p[3], nil
}

func parseRepo(name string) (repoName, error) {
	p := strings.Split(name, "/")
	if len(p) < 6 || p[4] != "repositories" {
		return repoName{}, status.Errorf(codes.InvalidArgument, "Invalid repository name %q: use projects/PROJECT_ID/locations/LOCATION/repositories/REPOSITORY_ID.", name)
	}
	project, location, err := parseLocation(strings.Join(p[:4], "/"))
	if err != nil {
		return repoName{}, err
	}
	if !repoIDPattern.MatchString(p[5]) {
		return repoName{}, status.Errorf(codes.InvalidArgument, "Invalid repository ID %q: use lowercase letters, digits and hyphens, starting with a letter.", p[5])
	}
	return repoName{project, location, p[5]}, nil
}

// splitUnder parses REPO/<kind>/<rest>, returning the repository and rest.
func splitUnder(name, kind string) (repoName, string, error) {
	parts := strings.SplitN(name, "/", 8)
	if len(parts) != 8 || parts[6] != kind || parts[7] == "" {
		return repoName{}, "", status.Errorf(codes.InvalidArgument, "Invalid name %q: use REPOSITORY_NAME/%s/ID.", name, kind)
	}
	r, err := parseRepo(strings.Join(parts[:6], "/"))
	return r, parts[7], err
}

// packageID is how Artifact Registry names an image as a package: its
// path, with / escaped.
func packageID(image string) string { return strings.ReplaceAll(image, "/", "%2F") }

// imageOf reverses packageID; it accepts the path unescaped too.
func imageOf(pkg string) (string, error) {
	image, err := url.PathUnescape(pkg)
	if err != nil || !imagePattern.MatchString(image) {
		return "", status.Errorf(codes.InvalidArgument, "Invalid package %q: use an image path, like my-app or team%%2Fmy-app.", pkg)
	}
	return image, nil
}

// splitDockerImage parses IMAGE@sha256:DIGEST from a dockerImages name.
func splitDockerImage(id string) (image, digest string, err error) {
	image, digest, ok := strings.Cut(id, "@")
	if ok {
		image, err = imageOf(image)
	}
	if !ok || err != nil || !digestPattern.MatchString(digest) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid Docker image %q: use IMAGE@sha256:DIGEST.", id)
	}
	return image, digest, nil
}

// registryPath is a parsed /v2/ path: PROJECT/REPO/IMAGE and what's asked
// of it.
type registryPath struct {
	Project, Repo, Image string
	Kind                 string // manifests, blobs, uploads, tags
	Ref                  string // tag or digest; upload ID
}

func parseRegistryPath(path string) (registryPath, bool) {
	out, ok := registry.ParsePath(path)
	if !ok {
		return registryPath{}, false
	}
	return parseRegistryName(out)
}

func parseRegistryName(out registry.Path) (registryPath, bool) {
	parts := strings.SplitN(out.Name, "/", 3)
	if len(parts) != 3 || gcplocal.ValidateProjectID(parts[0]) != nil || !repoIDPattern.MatchString(parts[1]) {
		return registryPath{}, false
	}
	return registryPath{Project: parts[0], Repo: parts[1], Image: parts[2], Kind: out.Kind, Ref: out.Ref}, true
}

const (
	dockerManifest = registry.DockerManifest
	dockerList     = registry.DockerList
	ociManifest    = registry.OCIManifest
	ociIndex       = registry.OCIIndex
)

type manifest struct{ registry.Manifest }

func (m manifest) blobs() []registry.Descriptor { return m.Blobs() }

func parseManifest(body []byte, contentType string) (manifest, string, error) {
	m, mt, err := registry.ParseManifest(body, contentType)
	return manifest{m}, mt, err
}

func isIndex(mediaType string) bool { return registry.IsIndex(mediaType) }

// parseImageRef splits an Artifact Registry image reference
// (LOCATION-docker.pkg.dev/PROJECT/REPO/IMAGE[:TAG|@DIGEST]) into its
// project, repository, and what follows the host.
func parseImageRef(ref string) (project, repo, path string, ok bool) {
	host, path, found := strings.Cut(ref, "/")
	if !found || !arHost.MatchString(host) {
		return "", "", "", false
	}
	parts := strings.SplitN(path, "/", 3)
	if len(parts) != 3 {
		return "", "", "", false
	}
	return parts[0], parts[1], path, true
}
