package sigv4

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var regionSuffix = regexp.MustCompile(`\.[a-z]{2}(-[a-z]+)+-\d$`)

var subresources = strings.Fields("acl accelerate analytics cors delete inventory legal-hold lifecycle location logging metrics notification object-lock partNumber policy policyStatus replication requestPayment restore retention tagging torrent uploadId uploads versionId versioning versions website response-cache-control response-content-disposition response-content-encoding response-content-language response-content-type response-expires")

func verifyV2(r *http.Request, q url.Values, c Credential, now time.Time) *Error {
	auth := r.Header.Get("Authorization")
	date := r.Header.Get("Date")
	token := r.Header.Get("X-Amz-Security-Token")
	var signature string
	if auth == "" {
		date, token, signature = q.Get("Expires"), q.Get("x-amz-security-token"), q.Get("Signature")
		exp, err := strconv.ParseInt(date, 10, 64)
		if err != nil || now.Unix() >= exp {
			return &Error{Code: "AccessDenied", Message: "Request has expired"}
		}
	} else {
		_, signature, _ = strings.Cut(auth, ":")
		toParse := date
		if amzDate := r.Header.Get("X-Amz-Date"); amzDate != "" {
			toParse, date = amzDate, ""
		}
		signedAt, err := http.ParseTime(toParse)
		if err != nil {
			signedAt, err = time.Parse(time.RFC1123Z, toParse)
		}
		if err != nil || now.Sub(signedAt) > 15*time.Minute || signedAt.Sub(now) > 15*time.Minute {
			return skew("s3", signedAt, now)
		}
	}
	if e := checkToken(c, token, "s3", now); e != nil {
		return e
	}
	headers := map[string][]string{}
	for k, values := range r.Header {
		name := strings.ToLower(k)
		if strings.HasPrefix(name, "x-amz-") {
			headers[name] = values
		}
	}
	canonical := r.URL.EscapedPath()
	if canonical == "" {
		canonical = "/"
	}
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	if bucket, _, ok := strings.Cut(host, ".s3"); ok && bucket != "" {
		canonical = "/" + regionSuffix.ReplaceAllString(bucket, "") + canonical
	}
	resources := map[string]string{}
	for _, k := range subresources {
		if q.Has(k) {
			resources[k] = k
			if v := q.Get(k); v != "" {
				resources[k] += "=" + v
			}
		}
	}
	var params []string
	for _, k := range sortedKeys(resources) {
		params = append(params, resources[k])
	}
	if len(params) > 0 {
		canonical += "?" + strings.Join(params, "&")
	}
	var b strings.Builder
	for _, field := range []string{r.Method, r.Header.Get("Content-MD5"), r.Header.Get("Content-Type"), date} {
		b.WriteString(field + "\n")
	}
	for _, name := range sortedKeys(headers) {
		var values []string
		for _, v := range headers[name] {
			values = append(values, strings.Join(strings.Fields(v), " "))
		}
		b.WriteString(name + ":" + strings.Join(values, ",") + "\n")
	}
	b.WriteString(canonical)
	message := b.String()
	verifier := hmac.New(sha1.New, []byte(c.Secret))
	verifier.Write([]byte(message))
	supplied, err := base64.StdEncoding.DecodeString(signature)
	if err != nil || !hmac.Equal(supplied, verifier.Sum(nil)) {
		return &Error{Code: "SignatureDoesNotMatch", Message: mismatch, StringToSign: message}
	}
	return nil
}
