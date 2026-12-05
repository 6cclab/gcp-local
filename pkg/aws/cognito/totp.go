package cognito

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"hash"
	"time"
)

// hotp is RFC 4226's HMAC-based one-time password.
func hotp(key []byte, counter uint64, digits int, h func() hash.Hash) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(h, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	code := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, code%mod)
}

// totpStep is RFC 6238's time step, in seconds.
const totpStep = 30

func totpCounter(t time.Time) int64 { return t.Unix() / totpStep }

// totp is the six digit code authenticator apps show for key at t.
func totp(key []byte, t time.Time) string {
	return hotp(key, uint64(totpCounter(t)), 6, sha1.New)
}

// checkTOTP accepts the code of the current step and of the one before and
// after, as authenticator apps drift. It returns the step that matched, so a
// code can't be used twice.
func checkTOTP(key []byte, code string, now time.Time) (step int64, ok bool) {
	c := totpCounter(now)
	for _, d := range []int64{0, -1, 1} {
		if hotp(key, uint64(c+d), 6, sha1.New) == code {
			return c + d, true
		}
	}
	return 0, false
}

// totpSecret is how Cognito shows a TOTP key: unpadded base32.
func totpSecret(key []byte) string {
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(key)
}

func parseTOTPSecret(s string) ([]byte, error) {
	return base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
}
