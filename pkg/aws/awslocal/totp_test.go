package awslocal

import (
	"crypto/sha1"
	"testing"
	"time"
)

// RFC 6238 appendix B, SHA-1, 8 digits; six digits are the last six.
func TestTOTPMatchesRFC6238(t *testing.T) {
	key := []byte("12345678901234567890")
	for _, v := range []struct {
		unix int64
		want string
	}{{59, "94287082"}, {1111111109, "07081804"}, {1234567890, "89005924"}, {20000000000, "65353130"}} {
		if got := HOTP(key, uint64(v.unix/TOTPStep), 8, sha1.New); got != v.want {
			t.Errorf("HOTP at %d = %s, want %s", v.unix, got, v.want)
		}
		if got, want := TOTP(key, time.Unix(v.unix, 0)), v.want[2:]; got != want {
			t.Errorf("TOTP at %d = %s, want %s", v.unix, got, want)
		}
	}
}

func TestCheckTOTPWindow(t *testing.T) {
	key := []byte("12345678901234567890")
	now := time.Unix(1111111111, 0)
	step := TOTPCounter(now)
	for _, c := range []struct {
		offset, window int64
		ok             bool
	}{{0, 1, true}, {-1, 1, true}, {1, 1, true}, {-2, 1, false}, {2, 1, false}, {-2, 2, true}, {5, 2, false}} {
		code := HOTP(key, uint64(step+c.offset), 6, sha1.New)
		got, ok := CheckTOTP(key, code, now, c.window)
		if ok != c.ok || ok && got != step+c.offset {
			t.Errorf("offset %d, window %d: step %d ok %v, want ok %v", c.offset, c.window, got, ok, c.ok)
		}
	}
}

func TestCheckTOTPPairNeedsConsecutiveSteps(t *testing.T) {
	key := []byte("12345678901234567890")
	now := time.Unix(1111111111, 0)
	step := TOTPCounter(now)
	code := func(n int64) string { return HOTP(key, uint64(n), 6, sha1.New) }
	if got, ok := CheckTOTPPair(key, code(step-1), code(step), now, 1); !ok || got != step {
		t.Errorf("consecutive pair: step %d ok %v, want %d", got, ok, step)
	}
	if _, ok := CheckTOTPPair(key, code(step), code(step), now, 1); ok {
		t.Error("the same code twice was accepted")
	}
	if _, ok := CheckTOTPPair(key, code(step-1), code(step+1), now, 1); ok {
		t.Error("a pair with a step between was accepted")
	}
	if _, ok := CheckTOTPPair(key, code(step), code(step-1), now, 1); ok {
		t.Error("a pair in the wrong order was accepted")
	}
	if got, ok := CheckTOTPPair(key, code(step-7), code(step-6), now, 10); !ok || got != step-6 {
		t.Errorf("drifted pair in a wide window: step %d ok %v, want %d", got, ok, step-6)
	}
}
