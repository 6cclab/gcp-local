package cognito

import (
	"encoding/base32"
	"hash"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

func hotp(key []byte, counter uint64, digits int, h func() hash.Hash) string {
	return awslocal.HOTP(key, counter, digits, h)
}

func totpCounter(t time.Time) int64 { return awslocal.TOTPCounter(t) }

// totp is the six digit code authenticator apps show for key at t.
func totp(key []byte, t time.Time) string { return awslocal.TOTP(key, t) }

// checkTOTP accepts the code of the current step and of the one before and
// after, as authenticator apps drift. It returns the step that matched, so a
// code can't be used twice.
func checkTOTP(key []byte, code string, now time.Time) (step int64, ok bool) {
	return awslocal.CheckTOTP(key, code, now, 1)
}

// totpSecret is how Cognito shows a TOTP key: unpadded base32.
func totpSecret(key []byte) string {
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(key)
}

func parseTOTPSecret(s string) ([]byte, error) {
	return base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
}
