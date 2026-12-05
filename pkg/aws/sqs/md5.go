package sqs

import (
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Attr is a message attribute: a typed value. DataType is String, Number or
// Binary, optionally with a custom suffix ("String.json").
type Attr struct {
	DataType         string   `json:"DataType"`
	StringValue      string   `json:"StringValue,omitempty"`
	BinaryValue      []byte   `json:"BinaryValue,omitempty"`
	StringListValues []string `json:"StringListValues,omitempty" query:"StringListValue,flat"`
	BinaryListValues [][]byte `json:"BinaryListValues,omitempty" query:"BinaryListValue,flat"`
}

func hexMD5(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

// MD5OfAttributes is the digest SQS returns as MD5OfMessageAttributes: the
// attributes sorted by name, each written as length-prefixed name and data
// type, a transport byte (1 for string and number, 2 for binary) and the
// length-prefixed value. Lengths are 4-byte big-endian. "" for no attributes.
func MD5OfAttributes(attrs map[string]Attr) string {
	if len(attrs) == 0 {
		return ""
	}
	names := make([]string, 0, len(attrs))
	for n := range attrs {
		names = append(names, n)
	}
	sort.Strings(names)
	var b []byte
	put := func(p []byte) {
		b = binary.BigEndian.AppendUint32(b, uint32(len(p)))
		b = append(b, p...)
	}
	for _, n := range names {
		a := attrs[n]
		put([]byte(n))
		put([]byte(a.DataType))
		if strings.HasPrefix(a.DataType, "Binary") {
			b = append(b, 2)
			put(a.BinaryValue)
		} else {
			b = append(b, 1)
			put([]byte(a.StringValue))
		}
	}
	return hexMD5(b)
}

var attrName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,256}$`)

// validateMessageAttrs applies SQS's limits: at most 10 attributes, names of
// letters, numerals, underscores, hyphens and periods that don't start with
// AWS. or Amazon., a known data type and a value to match it.
func validateMessageAttrs(attrs map[string]Attr) error {
	if len(attrs) > 10 {
		return errInvalidParam("Number of message attributes [%d] exceeds the allowed maximum [10].", len(attrs))
	}
	for name, a := range attrs {
		lower := strings.ToLower(name)
		if !attrName.MatchString(name) || strings.HasPrefix(lower, "aws.") || strings.HasPrefix(lower, "amazon.") ||
			strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
			return errInvalidParam("Invalid message attribute name '%s'. Names can contain letters, numerals, underscores, hyphens and periods, can't start or end with a period, and can't start with AWS. or Amazon.", name)
		}
		base, _, _ := strings.Cut(a.DataType, ".")
		switch base {
		case "String":
			if a.StringValue == "" {
				return errInvalidParam("Message (user) attribute '%s' must contain a non-empty value of type 'String'.", name)
			}
			if !validBody(a.StringValue) {
				return qerr("InvalidMessageContents", "", "Message (user) attribute '%s' contains invalid characters.", name)
			}
		case "Number":
			if _, err := strconv.ParseFloat(a.StringValue, 64); err != nil {
				return errInvalidParam("Could not cast message attribute '%s' value to number.", name)
			}
		case "Binary":
			if len(a.BinaryValue) == 0 {
				return errInvalidParam("Message (user) attribute '%s' must contain a non-empty value of type 'Binary'.", name)
			}
		case "":
			return errInvalidParam("The message attribute '%s' must contain non-empty message attribute type.", name)
		default:
			return errInvalidParam("The message attribute '%s' has an invalid message attribute type, the set of supported type prefixes is Binary, Number, and String.", name)
		}
		if len(a.StringListValues) > 0 || len(a.BinaryListValues) > 0 {
			return errInvalidParam("Message attribute list values in SendMessage operation are not supported.")
		}
	}
	return nil
}

// matchesName reports whether a ReceiveMessage name filter selects name:
// "All" or ".*" selects everything, "prefix.*" a prefix, anything else one name.
func matchesName(filters []string, name string) bool {
	for _, f := range filters {
		switch {
		case f == "All" || f == ".*":
			return true
		case strings.HasSuffix(f, ".*") && strings.HasPrefix(name, strings.TrimSuffix(f, ".*")):
			return true
		case f == name:
			return true
		}
	}
	return false
}
