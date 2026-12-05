// Package sigv4 verifies AWS request signatures without accessing credential storage.
package sigv4

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

const algorithm = "AWS4-HMAC-SHA256"
const timestamp = "20060102T150405Z"
const mismatch = "The request signature we calculated does not match the signature you provided. Check your AWS Secret Access Key and signing method."

type Error struct {
	Code, Message                  string
	StringToSign, CanonicalRequest string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

type Credential struct {
	Secret, Token string
	Expires       time.Time
}

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func mac(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func matches(key []byte, message, signature string) bool {
	supplied, err := hex.DecodeString(signature)
	return err == nil && hmac.Equal(mac(key, message), supplied)
}

func encode(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func queryString(q url.Values, presigned bool) string {
	var pairs []string
	for key, values := range q {
		if presigned && key == "X-Amz-Signature" {
			continue
		}
		for _, value := range values {
			pairs = append(pairs, encode(key)+"="+encode(value))
		}
	}
	// Sort keys and values independently, including prefix keys.
	slices.SortFunc(pairs, func(a, b string) int {
		ak, av, _ := strings.Cut(a, "=")
		bk, bv, _ := strings.Cut(b, "=")
		if cmp := strings.Compare(ak, bk); cmp != 0 {
			return cmp
		}
		return strings.Compare(av, bv)
	})
	return strings.Join(pairs, "&")
}

func canonicalPath(r *http.Request, service string) string {
	escaped := r.URL.EscapedPath()
	if escaped == "" {
		return "/"
	}
	if service == "s3" {
		return escaped
	}
	// An unescaped request target may contain Unicode in published AWS vectors.
	raw, _, _ := strings.Cut(r.RequestURI, "?")
	if strings.HasPrefix(raw, "/") && strings.ContainsFunc(raw, func(r rune) bool { return r > 127 }) {
		escaped = raw
	}
	normalized := path.Clean(escaped)
	if normalized != "/" && strings.HasSuffix(escaped, "/") {
		normalized += "/"
	}
	return strings.ReplaceAll(encode(normalized), "%2F", "/")
}

func canonicalHeaders(r *http.Request, names string) (string, bool) {
	var out strings.Builder
	previous := ""
	host := false
	for _, name := range strings.Split(names, ";") {
		if name <= previous || name != strings.ToLower(name) {
			return "", false
		}
		previous = name
		values := r.Header.Values(name)
		switch name {
		case "host":
			host = true
			values = []string{r.Host}
		case "content-length":
			values = []string{strconv.FormatInt(r.ContentLength, 10)}
		}
		if len(values) == 0 {
			return "", false
		}
		out.WriteString(name + ":")
		for i, value := range values {
			if i > 0 {
				out.WriteByte(',')
			}
			out.WriteString(strings.Join(strings.Fields(value), " "))
		}
		out.WriteByte('\n')
	}
	return out.String(), host
}

// Verify checks a signed request and restores the body for the service.
func Verify(r *http.Request, service string, credential Credential, now time.Time) *Error {
	q, err := url.ParseQuery(r.URL.RawQuery)
	bad := &Error{Code: "SignatureDoesNotMatch", Message: mismatch}
	if err != nil {
		return bad
	}
	auth := r.Header.Get("Authorization")
	if service == "s3" && (strings.HasPrefix(auth, "AWS ") || q.Has("AWSAccessKeyId")) {
		return verifyV2(r, q, credential, now)
	}
	presigned := auth == ""
	fields := map[string]string{}
	date, token := r.Header.Get("X-Amz-Date"), r.Header.Get("X-Amz-Security-Token")
	if presigned {
		if q.Get("X-Amz-Algorithm") != algorithm {
			return bad
		}
		for _, field := range []string{"Credential", "SignedHeaders", "Signature"} {
			fields[field] = q.Get("X-Amz-" + field)
		}
		date, token = q.Get("X-Amz-Date"), q.Get("X-Amz-Security-Token")
	} else {
		value, ok := strings.CutPrefix(auth, algorithm+" ")
		if !ok {
			return bad
		}
		for _, field := range strings.Split(value, ",") {
			key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
			if !ok || fields[key] != "" {
				return bad
			}
			fields[key] = value
		}
	}
	parts := strings.Split(fields["Credential"], "/")
	if len(parts) != 5 || parts[0] == "" || parts[2] == "" || parts[3] != service || parts[4] != "aws4_request" {
		return bad
	}
	signedAt, err := time.Parse(timestamp, date)
	if date == "" && !presigned {
		signedAt, err = http.ParseTime(r.Header.Get("Date"))
		date = signedAt.UTC().Format(timestamp)
	}
	if err != nil || parts[1] != signedAt.Format("20060102") {
		return bad
	}
	if e := checkToken(credential, token, service, now); e != nil {
		return e
	}
	if presigned {
		expires, err := strconv.ParseInt(q.Get("X-Amz-Expires"), 10, 64)
		if err != nil || expires < 1 || expires > 604800 {
			return bad
		}
		if !now.Before(signedAt.Add(time.Duration(expires) * time.Second)) {
			if service == "s3" {
				return &Error{Code: "AccessDenied", Message: "Request has expired"}
			}
			return expired(signedAt, now)
		}
	} else if now.Sub(signedAt) > 15*time.Minute {
		return skew(service, signedAt, now)
	}
	if signedAt.Sub(now) > 15*time.Minute {
		if service == "s3" {
			return skew(service, signedAt, now)
		}
		return &Error{Code: "SignatureDoesNotMatch", Message: fmt.Sprintf("Signature not yet current: %s is still later than %s (%s + 15 min.)", date, now.Add(15*time.Minute).UTC().Format(timestamp), now.UTC().Format(timestamp))}
	}
	names := fields["SignedHeaders"]
	headers, valid := canonicalHeaders(r, names)
	if !valid {
		return bad
	}
	requiredDate := "x-amz-date"
	if r.Header.Get("X-Amz-Date") == "" {
		requiredDate = "date"
	}
	signedNames := strings.Split(names, ";")
	if !presigned && (!slices.Contains(signedNames, requiredDate) ||
		(token != "" && !slices.Contains(signedNames, "x-amz-security-token"))) {
		return bad
	}
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if payload == "" {
		payload = q.Get("X-Amz-Content-Sha256")
	}
	if payload == "" && presigned && service == "s3" {
		payload = "UNSIGNED-PAYLOAD"
	}
	var body []byte
	if payload != "UNSIGNED-PAYLOAD" && r.Body != nil {
		body, err = io.ReadAll(r.Body)
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		if err != nil {
			return &Error{Code: "IncompleteBody", Message: "Could not read the request body."}
		}
	}
	scope := strings.Join(parts[1:], "/")
	key := mac(mac(mac(mac([]byte("AWS4"+credential.Secret), parts[1]), parts[2]), service), parts[4])
	bodyHash := digest(body)
	if payload == "" {
		payload = bodyHash
	}
	canonical := strings.Join([]string{r.Method, canonicalPath(r, service), queryString(q, presigned), headers, names, payload}, "\n")
	message := strings.Join([]string{algorithm, date, scope, digest([]byte(canonical))}, "\n")
	signature := fields["Signature"]
	if !matches(key, message, signature) {
		bad.StringToSign, bad.CanonicalRequest = message, canonical
		return bad
	}
	switch payload {
	case "UNSIGNED-PAYLOAD":
	case "STREAMING-AWS4-HMAC-SHA256-PAYLOAD", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER", "STREAMING-UNSIGNED-PAYLOAD-TRAILER":
		if service != "s3" {
			return bad
		}
		return verifyChunks(r, body, key, date, scope, signature, payload)
	default:
		if payload != bodyHash {
			return &Error{Code: "XAmzContentSHA256Mismatch", Message: "The provided 'x-amz-content-sha256' header does not match what was computed."}
		}
	}
	return nil
}

func checkToken(credential Credential, token, service string, now time.Time) *Error {
	if !credential.Expires.IsZero() && !now.Before(credential.Expires) {
		return &Error{Code: "ExpiredToken", Message: "The security token included in the request is expired"}
	}
	if !hmac.Equal([]byte(token), []byte(credential.Token)) {
		if service == "s3" {
			return &Error{Code: "InvalidToken", Message: "The provided token is malformed or otherwise invalid."}
		}
		return &Error{Code: "InvalidClientTokenId", Message: "The security token included in the request is invalid."}
	}
	return nil
}

func expired(signedAt, now time.Time) *Error {
	return &Error{Code: "SignatureDoesNotMatch", Message: fmt.Sprintf("Signature expired: %s is now earlier than %s (%s - 15 min.)", signedAt.Format(timestamp), now.Add(-15*time.Minute).UTC().Format(timestamp), now.UTC().Format(timestamp))}
}
func skew(service string, signedAt, now time.Time) *Error {
	if service == "s3" {
		return &Error{Code: "RequestTimeTooSkewed", Message: "The difference between the request time and the current time is too large."}
	}
	return expired(signedAt, now)
}
