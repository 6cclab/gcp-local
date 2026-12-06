package awslocal

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"hash"
	"time"
)

// HOTP is RFC 4226's HMAC-based one-time password.
func HOTP(key []byte, counter uint64, digits int, h func() hash.Hash) string {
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

// TOTPStep is RFC 6238's time step, in seconds.
const TOTPStep = 30

// TOTPCounter is the time step t falls in.
func TOTPCounter(t time.Time) int64 { return t.Unix() / TOTPStep }

// TOTP is the six digit code authenticator apps show for key at t.
func TOTP(key []byte, t time.Time) string {
	return HOTP(key, uint64(TOTPCounter(t)), 6, sha1.New)
}

// CheckTOTP accepts the code of the step at now and of the steps up to window
// before and after, as authenticator apps drift. It returns the step that
// matched, so a code can't be used twice.
func CheckTOTP(key []byte, code string, now time.Time, window int64) (step int64, ok bool) {
	c := TOTPCounter(now)
	for _, d := range orderedOffsets(window) {
		if HOTP(key, uint64(c+d), 6, sha1.New) == code {
			return c + d, true
		}
	}
	return 0, false
}

// CheckTOTPPair finds two consecutive steps, within window of now, whose
// codes are first and second. It returns the step of the second code.
func CheckTOTPPair(key []byte, first, second string, now time.Time, window int64) (step int64, ok bool) {
	c := TOTPCounter(now)
	for _, d := range orderedOffsets(window) {
		n := c + d
		if HOTP(key, uint64(n), 6, sha1.New) == first && HOTP(key, uint64(n+1), 6, sha1.New) == second {
			return n + 1, true
		}
	}
	return 0, false
}

// orderedOffsets is 0, -1, 1, -2, 2, ... up to window.
func orderedOffsets(window int64) []int64 {
	out := []int64{0}
	for i := int64(1); i <= window; i++ {
		out = append(out, -i, i)
	}
	return out
}
