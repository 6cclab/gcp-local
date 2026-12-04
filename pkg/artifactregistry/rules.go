package artifactregistry

// The rules Artifact Registry applies, as pure functions: names, image
// references, manifests, and how GCP image URIs map to the local registry.

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"local-stack/pkg/localstack"
)

var (
	locationPattern = regexp.MustCompile(`^[a-z]+(-[a-z]+)*[0-9]*$`)
	repoIDPattern   = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// imagePattern is a Docker repository path inside an Artifact Registry
	// repository: lowercase components separated by /.
	imagePattern  = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
	tagPattern    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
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
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || localstack.ValidateProjectID(p[1]) != nil || !locationPattern.MatchString(p[3]) {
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
	i := strings.Index(name, "/"+kind+"/")
	if i < 0 {
		return repoName{}, "", status.Errorf(codes.InvalidArgument, "Invalid name %q: use REPOSITORY_NAME/%s/ID.", name, kind)
	}
	r, err := parseRepo(name[:i])
	return r, name[i+len(kind)+2:], err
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

var registryRoutes = []struct {
	re   *regexp.Regexp
	kind string
}{
	{regexp.MustCompile(`^/v2/(.+)/manifests/([^/]+)$`), "manifests"},
	{regexp.MustCompile(`^/v2/(.+)/blobs/uploads/?([^/]*)$`), "uploads"},
	{regexp.MustCompile(`^/v2/(.+)/blobs/([^/]+)$`), "blobs"},
	{regexp.MustCompile(`^/v2/(.+)/tags/list$`), "tags"},
}

// parseRegistryPath reads a Docker Registry API path. The name is
// PROJECT/REPOSITORY/IMAGE, as after LOCATION-docker.pkg.dev/ in Google
// Cloud.
func parseRegistryPath(path string) (registryPath, bool) {
	for _, rt := range registryRoutes {
		m := rt.re.FindStringSubmatch(path)
		if m == nil {
			continue
		}
		parts := strings.SplitN(m[1], "/", 3)
		if len(parts) != 3 || localstack.ValidateProjectID(parts[0]) != nil || !repoIDPattern.MatchString(parts[1]) || !imagePattern.MatchString(parts[2]) {
			return registryPath{}, false
		}
		out := registryPath{Project: parts[0], Repo: parts[1], Image: parts[2], Kind: rt.kind}
		if len(m) > 2 {
			out.Ref = m[2]
		}
		return out, true
	}
	return registryPath{}, false
}

// Media types of the manifests the registry stores.
const (
	dockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	dockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	ociManifest    = "application/vnd.oci.image.manifest.v1+json"
	ociIndex       = "application/vnd.oci.image.index.v1+json"
)

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	ArtifactType  string       `json:"artifactType"`
	Config        *descriptor  `json:"config"`
	Layers        []descriptor `json:"layers"`
	Manifests     []descriptor `json:"manifests"`
}

// isIndex reports whether a media type lists other manifests.
func isIndex(mediaType string) bool { return mediaType == dockerList || mediaType == ociIndex }

// parseManifest reads a manifest and settles its media type: the
// Content-Type it was pushed with, else the one it declares.
func parseManifest(body []byte, contentType string) (manifest, string, error) {
	var m manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return manifest{}, "", err
	}
	mt := contentType
	if i := strings.IndexByte(mt, ';'); i >= 0 {
		mt = mt[:i]
	}
	mt = strings.TrimSpace(mt)
	if mt == "" || mt == "application/json" || mt == "application/octet-stream" {
		mt = m.MediaType
	}
	if mt == "" {
		switch {
		case m.Manifests != nil:
			mt = ociIndex
		default:
			mt = ociManifest
		}
	}
	switch mt {
	case dockerManifest, ociManifest:
		if m.Config == nil || !digestPattern.MatchString(m.Config.Digest) {
			return manifest{}, "", errInvalidManifest("it has no config")
		}
		for _, l := range m.Layers {
			if !digestPattern.MatchString(l.Digest) {
				return manifest{}, "", errInvalidManifest("a layer has an invalid digest")
			}
		}
	case dockerList, ociIndex:
		for _, d := range m.Manifests {
			if !digestPattern.MatchString(d.Digest) {
				return manifest{}, "", errInvalidManifest("an entry has an invalid digest")
			}
		}
	default:
		return manifest{}, "", errInvalidManifest("local-stack stores Docker and OCI image manifests and indexes, not " + mt)
	}
	return m, mt, nil
}

type invalidManifest string

func (e invalidManifest) Error() string { return string(e) }

func errInvalidManifest(why string) error { return invalidManifest(why) }

// blobs lists the blobs an image manifest refers to: its config and layers.
func (m manifest) blobs() []descriptor {
	var out []descriptor
	if m.Config != nil {
		out = append(out, *m.Config)
	}
	return append(out, m.Layers...)
}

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
