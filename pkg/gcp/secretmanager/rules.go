package secretmanager

// Pure rules of the Secret Manager API, kept free of I/O so they can be
// unit-tested.

import (
	"hash/crc32"
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// maxPayload is the largest secret value Secret Manager accepts.
const maxPayload = 64 << 10

var secretIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

var (
	locationPattern      = regexp.MustCompile(`^[a-z]+(?:-[a-z]+)+[0-9]+$`)
	projectNumberPattern = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)
	topicPattern         = regexp.MustCompile(`^projects/[^/]+/topics/[A-Za-z][A-Za-z0-9._~+%-]{2,254}$`)
)

// secretName is a parsed "projects/{project}/secrets/{secret}", or for a
// regional secret "projects/{project}/locations/{location}/secrets/{secret}".
// Project is an ID or a number until the service resolves it.
type secretName struct{ Project, Location, ID string }

func (n secretName) String() string {
	if n.Location != "" {
		return "projects/" + n.Project + "/locations/" + n.Location + "/secrets/" + n.ID
	}
	return "projects/" + n.Project + "/secrets/" + n.ID
}

// validProject accepts a project ID or a project number.
func validProject(p string) bool {
	return gcplocal.ValidateProjectID(p) == nil || projectNumberPattern.MatchString(p)
}

// parseParent splits "projects/P" or "projects/P/locations/L".
func parseParent(parent string) (project, location string, err error) {
	parts := strings.Split(parent, "/")
	switch {
	case len(parts) == 2 && parts[0] == "projects" && validProject(parts[1]):
		return parts[1], "", nil
	case len(parts) == 4 && parts[0] == "projects" && validProject(parts[1]) && parts[2] == "locations":
		if !locationPattern.MatchString(parts[3]) {
			return "", "", status.Errorf(codes.InvalidArgument, "Invalid location %q in %q: use a region like europe-west1.", parts[3], parent)
		}
		return parts[1], parts[3], nil
	}
	return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID or projects/PROJECT_ID/locations/LOCATION.", parent)
}

func parseSecretName(name string) (secretName, error) {
	parts := strings.Split(name, "/")
	var sn secretName
	switch {
	case len(parts) == 4 && parts[0] == "projects" && parts[2] == "secrets":
		sn = secretName{Project: parts[1], ID: parts[3]}
	case len(parts) == 6 && parts[0] == "projects" && parts[2] == "locations" && parts[4] == "secrets":
		if !locationPattern.MatchString(parts[3]) {
			return secretName{}, status.Errorf(codes.InvalidArgument, "Invalid location %q in %q: use a region like europe-west1.", parts[3], name)
		}
		sn = secretName{Project: parts[1], Location: parts[3], ID: parts[5]}
	default:
		return secretName{}, status.Errorf(codes.InvalidArgument, "Invalid secret name %q: use projects/PROJECT_ID/secrets/SECRET_ID or projects/PROJECT_ID/locations/LOCATION/secrets/SECRET_ID.", name)
	}
	if !validProject(sn.Project) {
		return secretName{}, status.Errorf(codes.InvalidArgument, "Invalid project ID in %q.", name)
	}
	if !secretIDPattern.MatchString(sn.ID) {
		return secretName{}, status.Errorf(codes.InvalidArgument, "Invalid secret ID %q: use 1 to 255 letters, digits, - and _.", sn.ID)
	}
	return sn, nil
}

// parseVersionName splits "projects/p/secrets/s/versions/{v}"; v is a number,
// "latest" or an alias.
func parseVersionName(name string) (secretName, string, error) {
	i := strings.LastIndex(name, "/versions/")
	if i < 0 {
		return secretName{}, "", status.Errorf(codes.InvalidArgument, "Invalid secret version name %q: use projects/PROJECT_ID/secrets/SECRET_ID/versions/VERSION.", name)
	}
	sn, err := parseSecretName(name[:i])
	if err != nil {
		return secretName{}, "", err
	}
	v := name[i+len("/versions/"):]
	if v == "" || strings.Contains(v, "/") {
		return secretName{}, "", status.Errorf(codes.InvalidArgument, "Invalid secret version name %q.", name)
	}
	return sn, v, nil
}

// resolveVersion turns a version reference into a version number: a number
// as is, "latest" the newest version (latest, 0 if none), an alias through
// the secret's aliases.
func resolveVersion(ref string, latest int64, aliases map[string]int64) (int64, error) {
	if ref == "latest" {
		if latest == 0 {
			return 0, status.Error(codes.NotFound, "The secret has no versions.")
		}
		return latest, nil
	}
	if n, err := strconv.ParseInt(ref, 10, 64); err == nil {
		if n < 1 {
			return 0, status.Errorf(codes.InvalidArgument, "Invalid version %q: versions start at 1.", ref)
		}
		return n, nil
	}
	if n, ok := aliases[ref]; ok {
		return n, nil
	}
	return 0, status.Errorf(codes.NotFound, "Secret version %q not found: it isn't a version number, latest or an alias of the secret.", ref)
}

// checkPayload checks a payload's size and, when the client sent one, its
// CRC32C (Castagnoli) checksum.
func checkPayload(data []byte, crc *int64) error {
	if len(data) > maxPayload {
		return status.Errorf(codes.InvalidArgument, "The secret value is %d bytes; the limit is 64 KiB.", len(data))
	}
	if crc != nil && int64(crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))) != *crc {
		return status.Error(codes.InvalidArgument, "The payload's data_crc32c checksum doesn't match its data.")
	}
	return nil
}

func crc32c(data []byte) int64 {
	return int64(crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)))
}

const (
	minRotationPeriod = time.Hour
	minDestroyTTL     = 24 * time.Hour
)

// validateSecret checks the settings of a secret that Secret Manager
// validates: topics, rotation and the version destroy TTL. A regional secret
// has no replication policy and a global one needs it.
func validateSecret(sec *secretmanagerpb.Secret, regional bool) error {
	if regional && sec.GetReplication() != nil {
		return status.Error(codes.InvalidArgument, "A regional secret has no replication policy: it lives in the location of its name.")
	}
	if !regional && sec.GetReplication().GetReplication() == nil {
		return status.Error(codes.InvalidArgument, "The secret needs a replication policy: automatic or user_managed.")
	}
	for _, t := range sec.GetTopics() {
		if !topicPattern.MatchString(t.GetName()) {
			return status.Errorf(codes.InvalidArgument, "Invalid topic %q: use projects/PROJECT_ID/topics/TOPIC_ID.", t.GetName())
		}
	}
	if r := sec.GetRotation(); r != nil {
		if len(sec.GetTopics()) == 0 {
			return status.Error(codes.InvalidArgument, "Rotation needs at least one topic: Secret Manager sends the rotation message to it.")
		}
		if r.GetRotationPeriod() != nil && r.GetNextRotationTime() == nil {
			return status.Error(codes.InvalidArgument, "rotation.next_rotation_time is required when rotation.rotation_period is set.")
		}
		if p := r.GetRotationPeriod(); p != nil && p.AsDuration() < minRotationPeriod {
			return status.Error(codes.InvalidArgument, "rotation.rotation_period must be at least 3600s (1 hour).")
		}
	}
	if ttl := sec.GetVersionDestroyTtl(); ttl != nil && ttl.AsDuration() < minDestroyTTL {
		return status.Error(codes.InvalidArgument, "version_destroy_ttl must be at least 86400s (24 hours).")
	}
	return nil
}

// nextRotation is the rotation time after one at next has been handled at
// now: the next whole period past now, or none (the zero time) for a one-off
// rotation with no period.
func nextRotation(next, now time.Time, period *durationpb.Duration) time.Time {
	p := period.AsDuration()
	if p <= 0 {
		return time.Time{}
	}
	for !next.After(now) {
		next = next.Add(p)
	}
	return next
}
