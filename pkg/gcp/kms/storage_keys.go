package kms

import (
	"errors"
	"fmt"
	"strings"

	"cloud.google.com/go/kms/apiv1/kmspb"

	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
)

// Why a key can't be used for encryption.
var (
	ErrKeyNotFound = errors.New("key not found")
	ErrKeyDenied   = errors.New("key not shared with the caller")
	ErrKeyDisabled = errors.New("key version not enabled")
)

// EncrypterRole is the role a service agent needs on a key to encrypt with it.
const EncrypterRole = "roles/cloudkms.cryptoKeyEncrypterDecrypter"

// CheckKey tells Cloud Storage (and other services that encrypt with a
// customer-managed key) whether name, a crypto key or one of its versions, can
// encrypt data now. It returns the version that would be used: the key's
// primary version, or the one named. With a member (such as
// "serviceAccount:service-123@gs-project-accounts.iam.gserviceaccount.com")
// the member must hold EncrypterRole on the key or its key ring; an empty
// member skips that check, for reads. The error wraps ErrKeyNotFound,
// ErrKeyDenied or ErrKeyDisabled.
func (s *Service) CheckKey(name, member string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keyName, verName := name, ""
	if i := strings.Index(name, "/cryptoKeyVersions/"); i >= 0 {
		keyName, verName = name[:i], name
	}
	ring, _, err := parseKey(keyName)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrKeyNotFound, keyName)
	}
	db, k, err := s.keyLocked(keyName)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrKeyNotFound, keyName)
	}
	if k.Purpose != kmspb.CryptoKey_ENCRYPT_DECRYPT {
		return "", fmt.Errorf("%w: %s is not an encryption key", ErrKeyNotFound, keyName)
	}
	if member != "" {
		allowed := false
		for _, resource := range []string{keyName, ring.String()} {
			p, err := iampolicy.Get(db, resource, nil)
			if err != nil {
				return "", err
			}
			for _, b := range p.GetBindings() {
				if b.Role != EncrypterRole {
					continue
				}
				for _, m := range b.Members {
					allowed = allowed || m == member
				}
			}
		}
		if !allowed {
			return "", fmt.Errorf("%w: %s on %s", ErrKeyDenied, member, keyName)
		}
	}
	if verName == "" {
		if k.Primary == nil {
			return "", fmt.Errorf("%w: %s has no primary version", ErrKeyDisabled, keyName)
		}
		verName = k.Primary.Name
	}
	ver, err := s.loadVersionLocked(db, verName)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrKeyNotFound, verName)
	}
	if ver.v.State != kmspb.CryptoKeyVersion_ENABLED {
		return "", fmt.Errorf("%w: %s is %s", ErrKeyDisabled, verName, ver.v.State)
	}
	return verName, nil
}
