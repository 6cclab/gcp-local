// Package registry implements the Docker Registry HTTP API and storage.
package registry

import (
	"encoding/json"
	"regexp"
	"strings"
)

var (
	NamePattern   = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
	TagPattern    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	DigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

type Path struct{ Name, Kind, Ref string }

var registryRoutes = []struct {
	re   *regexp.Regexp
	kind string
}{
	{regexp.MustCompile(`^/v2/(.+)/manifests/([^/]+)$`), "manifests"},
	{regexp.MustCompile(`^/v2/(.+)/blobs/uploads/?([^/]*)$`), "uploads"},
	{regexp.MustCompile(`^/v2/(.+)/blobs/([^/]+)$`), "blobs"},
	{regexp.MustCompile(`^/v2/(.+)/tags/list$`), "tags"},
}

// ParsePath splits a Distribution request into its image name and operation.
func ParsePath(path string) (Path, bool) {
	for _, route := range registryRoutes {
		match := route.re.FindStringSubmatch(path)
		if match == nil || !NamePattern.MatchString(match[1]) {
			continue
		}
		p := Path{Name: match[1], Kind: route.kind}
		if len(match) > 2 {
			p.Ref = match[2]
		}
		return p, true
	}
	return Path{}, false
}

// Media types of the manifests the registry stores.
const (
	DockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	DockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	OCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	OCIIndex       = "application/vnd.oci.image.index.v1+json"
)

type Descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type Manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	ArtifactType  string       `json:"artifactType"`
	Config        *Descriptor  `json:"config"`
	Layers        []Descriptor `json:"layers"`
	Manifests     []Descriptor `json:"manifests"`
}

// IsIndex reports whether a media type lists other manifests.
func IsIndex(mediaType string) bool { return mediaType == DockerList || mediaType == OCIIndex }

// ParseManifest reads a manifest and settles its media type: the
// Content-Type it was pushed with, else the one it declares.
func ParseManifest(body []byte, contentType string) (Manifest, string, error) {
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return Manifest{}, "", err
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
			mt = OCIIndex
		default:
			mt = OCIManifest
		}
	}
	switch mt {
	case DockerManifest, OCIManifest:
		if m.Config == nil || !DigestPattern.MatchString(m.Config.Digest) {
			return Manifest{}, "", errInvalidManifest("it has no config")
		}
		for _, l := range m.Layers {
			if !DigestPattern.MatchString(l.Digest) {
				return Manifest{}, "", errInvalidManifest("a layer has an invalid digest")
			}
		}
	case DockerList, OCIIndex:
		for _, d := range m.Manifests {
			if !DigestPattern.MatchString(d.Digest) {
				return Manifest{}, "", errInvalidManifest("an entry has an invalid digest")
			}
		}
	default:
		return Manifest{}, "", errInvalidManifest("Only Docker and OCI image manifests and indexes are supported, not " + mt)
	}
	return m, mt, nil
}

type invalidManifest string

func (e invalidManifest) Error() string { return string(e) }

func errInvalidManifest(why string) error { return invalidManifest(why) }

// blobs lists the blobs an image manifest refers to: its config and layers.
func (m Manifest) Blobs() []Descriptor {
	var out []Descriptor
	if m.Config != nil {
		out = append(out, *m.Config)
	}
	return append(out, m.Layers...)
}
