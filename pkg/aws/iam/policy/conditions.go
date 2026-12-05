package policy

import (
	"bytes"
	"encoding/base64"
	"math/big"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

func condition(operator string, values, expected []string, context map[string][]string) bool {
	quantifier, op, qualified := strings.Cut(operator, ":")
	if !qualified {
		op = quantifier
		quantifier = ""
	} else if quantifier != "ForAllValues" && quantifier != "ForAnyValue" {
		return false
	}
	op, optional := strings.CutSuffix(op, "IfExists")
	if op == "Null" {
		for _, value := range expected {
			b, err := strconv.ParseBool(value)
			if err == nil && b == (len(values) == 0) {
				return true
			}
		}
		return false
	}
	predicate, negative := comparison(op)
	if predicate == nil {
		return false
	}
	if len(values) == 0 {
		return optional || quantifier == "ForAllValues" || quantifier == "" && negative
	}
	for _, actual := range values {
		match := false
		for _, value := range expected {
			target, ok := expand(value, context)
			if ok && predicate(actual, target) {
				match = true
				break
			}
		}
		if negative {
			match = !match
		}
		switch {
		case quantifier == "ForAllValues" || quantifier == "" && negative:
			if !match {
				return false
			}
		case match:
			return true
		}
	}
	return quantifier == "ForAllValues" || quantifier == "" && negative
}

type predicate func(string, string) bool

func comparison(op string) (predicate, bool) {
	switch op {
	case "StringEquals", "StringNotEquals":
		return func(a, b string) bool { return a == b }, op == "StringNotEquals"
	case "StringEqualsIgnoreCase", "StringNotEqualsIgnoreCase":
		return strings.EqualFold, op == "StringNotEqualsIgnoreCase"
	case "StringLike", "StringNotLike", "ArnEquals", "ArnLike", "ArnNotEquals", "ArnNotLike":
		return func(a, b string) bool { return wildcard(b, a) }, strings.Contains(op, "Not")
	case "Bool":
		return func(a, b string) bool {
			x, e := strconv.ParseBool(a)
			y, f := strconv.ParseBool(b)
			return e == nil && f == nil && x == y
		}, false
	case "BinaryEquals":
		return func(a, b string) bool {
			x, e := base64.StdEncoding.DecodeString(a)
			y, f := base64.StdEncoding.DecodeString(b)
			return e == nil && f == nil && bytes.Equal(x, y)
		}, false
	case "IpAddress", "NotIpAddress":
		return func(a, b string) bool {
			ip, err := netip.ParseAddr(a)
			if err != nil {
				return false
			}
			if prefix, err := netip.ParsePrefix(b); err == nil {
				return prefix.Contains(ip)
			}
			addr, err := netip.ParseAddr(b)
			return err == nil && addr == ip
		}, op == "NotIpAddress"
	}
	var compare func(string, string) (int, bool)
	switch {
	case strings.HasPrefix(op, "Numeric"):
		op = strings.TrimPrefix(op, "Numeric")
		compare = func(a, b string) (int, bool) {
			x, ok := new(big.Rat).SetString(a)
			y, valid := new(big.Rat).SetString(b)
			if !ok || !valid {
				return 0, false
			}
			return x.Cmp(y), true
		}
	case strings.HasPrefix(op, "Date"):
		op = strings.TrimPrefix(op, "Date")
		compare = func(a, b string) (int, bool) {
			x, e := parseTime(a)
			y, f := parseTime(b)
			return x.Compare(y), e == nil && f == nil
		}
	default:
		return nil, false
	}
	var accepts func(int) bool
	switch op {
	case "Equals", "NotEquals":
		accepts = func(n int) bool { return n == 0 }
	case "LessThan":
		accepts = func(n int) bool { return n < 0 }
	case "LessThanEquals":
		accepts = func(n int) bool { return n <= 0 }
	case "GreaterThan":
		accepts = func(n int) bool { return n > 0 }
	case "GreaterThanEquals":
		accepts = func(n int) bool { return n >= 0 }
	default:
		return nil, false
	}
	return func(a, b string) bool { n, ok := compare(a, b); return ok && accepts(n) }, op == "NotEquals"
}

func parseTime(value string) (time.Time, error) {
	if epoch, err := strconv.ParseInt(value, 10, 64); err == nil {
		return time.Unix(epoch, 0), nil
	}
	return time.Parse(time.RFC3339, value)
}
