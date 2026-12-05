package awslocal

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

// idChars are the characters of AWS's unique ids and access key ids.
const idChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

// NewID is a new unique id with AWS's prefix for the kind: "AIDA" for users,
// "AROA" for roles, "AKIA" for access keys, "ASIA" for session keys.
func NewID(prefix string) string {
	b := make([]byte, 16)
	rand.Read(b)
	for i := range b {
		b[i] = idChars[int(b[i])%len(idChars)]
	}
	return prefix + string(b)
}

// StableID is an id derived from a name, the same each time: for things
// aws-local doesn't store but must name consistently.
func StableID(prefix, name string) string {
	sum := sha256.Sum256([]byte(name))
	return prefix + strings.ToUpper(hex.EncodeToString(sum[:8]))
}

// RandomSecret is n random characters, for secret keys and tokens.
func RandomSecret(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawStdEncoding.EncodeToString(b)[:n]
}
