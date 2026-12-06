package protocol

import (
	"context"
	"net/http"
	"strings"
)

// Scope is what a request's SigV4 credential says: the access key, the region
// and the service it was signed for. Signatures aren't checked.
type Scope struct {
	AccessKey string
	Region    string
	Service   string
}

// SigV4A is the algorithm name of Signature Version 4A.
const SigV4A = "AWS4-ECDSA-P256-SHA256"

// SigningScope reads the credential scope from the Authorization header
// ("AWS4-HMAC-SHA256 Credential=AKID/20261204/us-east-1/sqs/aws4_request,
// ...") or, for a presigned URL, the X-Amz-Credential query parameter. ok is
// false for an unsigned request.
func SigningScope(r *http.Request) (Scope, bool) {
	cred := ""
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "AWS4-HMAC-SHA256") || strings.HasPrefix(auth, SigV4A) {
		_, rest, found := strings.Cut(auth, "Credential=")
		if found {
			cred, _, _ = strings.Cut(rest, ",")
		}
	} else if strings.HasPrefix(auth, "AWS ") {
		// SigV2 (old S3 clients): "AWS AKID:signature", no scope.
		key, _, _ := strings.Cut(strings.TrimPrefix(auth, "AWS "), ":")
		return Scope{AccessKey: key, Service: "s3"}, true
	}
	if cred == "" {
		cred = r.URL.Query().Get("X-Amz-Credential")
	}
	parts := strings.Split(strings.TrimSpace(cred), "/")
	// SigV4A, which Multi-Region Access Points need, signs for every Region:
	// its credential scope has no Region (KEY/DATE/SERVICE/aws4_request).
	if len(parts) == 4 && parts[3] == "aws4_request" {
		return Scope{AccessKey: parts[0], Service: parts[2]}, true
	}
	if len(parts) != 5 || parts[4] != "aws4_request" {
		return Scope{}, false
	}
	return Scope{AccessKey: parts[0], Region: parts[2], Service: parts[3]}, true
}

// Caller is who a request acts as: the account and region its resources are
// in, and the identity STS reports for it.
type Caller struct {
	Account   string
	Region    string
	AccessKey string
	// Arn is the caller's identity: the account root, an IAM user, or an
	// assumed role session.
	Arn    string
	UserID string
}

type callerKey struct{}

// WithCaller returns ctx carrying c.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// CallerFrom returns the caller in ctx. Code that runs outside a request
// (tests, the console) gets the default account and region from the edge, so
// a missing caller is a programming error.
func CallerFrom(ctx context.Context) Caller {
	c, ok := ctx.Value(callerKey{}).(Caller)
	if !ok {
		panic("protocol: no caller in context")
	}
	return c
}

func LookupCaller(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(Caller)
	return c, ok
}
