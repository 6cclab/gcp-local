package secretmanager

// Pure rules of the Secret Manager API, kept free of I/O so they can be
// unit-tested.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"fmt"
	"hash/crc32"
	"regexp"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"local-stack/pkg/localstack"
)

// maxPayload is the largest secret value Secret Manager accepts.
const maxPayload = 64 << 10

var secretIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

// secretName is a parsed "projects/{project}/secrets/{secret}".
type secretName struct{ Project, ID string }

func (n secretName) String() string { return "projects/" + n.Project + "/secrets/" + n.ID }

func parseProject(parent string) (string, error) {
	p, ok := strings.CutPrefix(parent, "projects/")
	if !ok || localstack.ValidateProjectID(p) != nil {
		if strings.Contains(p, "/locations/") {
			return "", status.Error(codes.Unimplemented, "local-stack doesn't emulate regional secrets.")
		}
		return "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID.", parent)
	}
	return p, nil
}

func parseSecretName(name string) (secretName, error) {
	parts := strings.Split(name, "/")
	if len(parts) == 6 && parts[2] == "locations" {
		return secretName{}, status.Error(codes.Unimplemented, "local-stack doesn't emulate regional secrets.")
	}
	if len(parts) != 4 || parts[0] != "projects" || parts[2] != "secrets" {
		return secretName{}, status.Errorf(codes.InvalidArgument, "Invalid secret name %q: use projects/PROJECT_ID/secrets/SECRET_ID.", name)
	}
	if localstack.ValidateProjectID(parts[1]) != nil {
		return secretName{}, status.Errorf(codes.InvalidArgument, "Invalid project ID in %q.", name)
	}
	if !secretIDPattern.MatchString(parts[3]) {
		return secretName{}, status.Errorf(codes.InvalidArgument, "Invalid secret ID %q: use 1 to 255 letters, digits, - and _.", parts[3])
	}
	return secretName{parts[1], parts[3]}, nil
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

// ---- Encryption at rest ----

// sealer encrypts secret values with AES-256-GCM. The version name is bound
// in as additional data, so a value can't be moved to another version.
type sealer struct{ aead cipher.AEAD }

func newSealer(key []byte) (*sealer, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("encryption key is %d bytes, want 32", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &sealer{aead}, nil
}

func (s *sealer) seal(plain []byte, version string) []byte {
	nonce := make([]byte, s.aead.NonceSize())
	rand.Read(nonce)
	return s.aead.Seal(nonce, nonce, plain, []byte(version))
}

func (s *sealer) open(sealed []byte, version string) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(sealed) < n {
		return nil, fmt.Errorf("stored value for %s is truncated", version)
	}
	plain, err := s.aead.Open(nil, sealed[:n], sealed[n:], []byte(version))
	if err != nil {
		return nil, fmt.Errorf("decrypt %s: %w (was the encryption key replaced?)", version, err)
	}
	return plain, nil
}
