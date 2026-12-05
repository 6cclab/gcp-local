package cognito

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"strings"
	"unicode"
)

// symbols are the characters Cognito counts as symbols in a password.
const symbols = "^$*.[]{}()?\"!@#%&/\\,><':;|_~`=+-"

// checkPassword applies a pool's password policy. It returns Cognito's
// reason for the first rule the password breaks, or "" when it passes.
func checkPassword(p passwordPolicy, pw string) string {
	if len(pw) < p.MinimumLength {
		return "Password not long enough"
	}
	if strings.TrimSpace(pw) != pw {
		return "Password must not start or end with a space"
	}
	var upper, lower, digit, symbol bool
	for _, r := range pw {
		switch {
		case unicode.IsUpper(r):
			upper = true
		case unicode.IsLower(r):
			lower = true
		case unicode.IsDigit(r):
			digit = true
		case strings.ContainsRune(symbols, r) || unicode.IsSpace(r):
			symbol = true
		}
	}
	switch {
	case on(p.RequireUppercase) && !upper:
		return "Password must have uppercase characters"
	case on(p.RequireLowercase) && !lower:
		return "Password must have lowercase characters"
	case on(p.RequireNumbers) && !digit:
		return "Password must have numeric characters"
	case on(p.RequireSymbols) && !symbol:
		return "Password must have symbol characters"
	}
	return ""
}

// on reads a policy flag that is on unless it says otherwise.
func on(b *bool) bool { return b == nil || *b }

// pbkdf2Rounds is the cost of the stored password hash. The hash only has to
// keep passwords out of the state files, and the tests make thousands.
const pbkdf2Rounds = 4096

func hashPassword(pw string, salt []byte) []byte {
	h, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Rounds, 32)
	if err != nil {
		panic(err)
	}
	return h
}

func samePassword(pw string, salt, hash []byte) bool {
	return subtle.ConstantTimeCompare(hashPassword(pw, salt), hash) == 1
}
