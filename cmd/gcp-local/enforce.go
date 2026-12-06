package main

import (
	"net/http"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gcp-local/pkg/gcp/gateway"
	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/gcp/hierarchy"
	"gcp-local/pkg/gcp/iam"
	"gcp-local/pkg/gcp/iamcheck"
	"gcp-local/pkg/gcp/oidc"
	"gcp-local/pkg/gcp/storage"
)

// enforcement is IAM enforcement ("iam": {"enforce": true}): the guard that
// checks callers of the services that support it, and what lets gcp-local's
// own calls between services through. Every method does nothing when
// enforcement is off, so start.go calls them unconditionally.
type enforcement struct {
	on     bool
	guard  *iamcheck.Guard
	tokens *iamcheck.Tokens
	iam    *iam.Service
	addrs  []string // host:port of every enabled service
}

func newEnforcement(cfg *gcplocal.Config, store *storage.Service, accounts *iam.Service, hier *hierarchy.Store) *enforcement {
	e := &enforcement{on: cfg.IAM.Enforce, tokens: iamcheck.NewTokens(nil, nil)}
	e.tokens.VerifyJWT = accounts.VerifyJWT
	e.iam = accounts
	// Workload identity federation checks AWS identities against aws-local,
	// at the address the AWS SDKs' own variables name. Unset refuses them.
	endpoint := os.Getenv("AWS_ENDPOINT_URL_STS")
	if endpoint == "" {
		endpoint = os.Getenv("AWS_ENDPOINT_URL")
	}
	accounts.SetAWSEndpoint(endpoint)
	if !e.on {
		return e
	}
	e.guard = iamcheck.New(iamcheck.Options{
		StateDir: cfg.StateDir, Tokens: e.tokens, Account: accounts.Account, Bucket: store.BucketPolicy,
		CustomRoleHas: accounts.CustomRoleHas, DenyPolicies: accounts.DenyPolicies,
		Hierarchy: hier,
	})
	for _, sc := range cfg.Services {
		if sc.Enabled {
			e.addrs = append(e.addrs, sc.Addr())
		}
	}
	// Key files made from now on send their signed JWT to the gateway.
	accounts.SetTokenURL(cfg.Services["gateway"].EndpointURL() + "/oauth2/token")
	// Bucket notifications publish as the bucket project's Storage agent.
	store.SetPublishCheck(func(member, topic string) bool { return e.guard.Allowed(member, "pubsub.topics.publish", topic) })
	return e
}

func (e *enforcement) Close() {
	if e.guard != nil {
		e.guard.Close()
	}
}

// wrap guards a service whose API is proto-based.
func (e *enforcement) wrap(h http.Handler) http.Handler {
	if !e.on {
		return h
	}
	return e.guard.Wrap(h)
}

// storage guards Cloud Storage.
func (e *enforcement) storage(h http.Handler) http.Handler {
	if !e.on {
		return h
	}
	return e.guard.WrapStorage(h)
}

// client returns the HTTP client a service uses to call other services, or
// nil (the service's own default) when enforcement is off. It calls
// gcp-local's own APIs as gcp-local:admin. Cloud Tasks and Cloud Scheduler
// don't use it: their targets see the task's or job's own token, as in
// Google Cloud.
func (e *enforcement) client(timeout ...time.Duration) *http.Client {
	if !e.on {
		return nil
	}
	c := &http.Client{}
	if len(timeout) > 0 {
		c.Timeout = timeout[0]
	}
	return iamcheck.Internal(c, e.addrs...)
}

// mount serves, with or without enforcement, the public key that verifies
// delivery ID tokens (/oauth2/v3/certs), the IAM Credentials API
// (/iam_credentials), the public keys of service accounts (/robot and
// /service_accounts) and the Security Token Service (/sts). With enforcement
// on it also serves the key files' token endpoint and guards the gateway's
// project policies and the credentials API.
func (e *enforcement) mount(gw *gateway.Gateway, signer *oidc.Signer) {
	certs := e.iam.CertsHandler()
	gw.Mount("robot", certs)
	gw.Mount("service_accounts", certs)
	gw.Mount("sts", e.iam.STSHandler(e.tokens))
	if !e.on {
		gw.Mount("oauth2", signer.Handler(nil))
		gw.Mount("iam_credentials", e.iam.CredentialsHandler(e.tokens, nil))
		return
	}
	gw.SetGuard(e.guard)
	gw.Mount("oauth2", signer.Handler(e.iam.TokenHandler(e.tokens)))
	gw.Mount("iam_credentials", e.iam.CredentialsHandler(e.tokens, e.guard))
}

func (e *enforcement) pubsubExportAllowed(member, permission, resource string) bool {
	if bucket, ok := strings.CutPrefix(resource, "projects/_/buckets/"); ok {
		return e.guard.AllowedOnBucket(member, permission, bucket)
	}
	return e.guard.Check(iamcheck.Principal{Member: member}, permission, resource, []string{"datasets", "tables"}) == nil
}

func (e *enforcement) loggingSinkAllowed(member, permission, resource string) error {
	if bucket, ok := strings.CutPrefix(resource, "projects/_/buckets/"); ok {
		if e.guard.AllowedOnBucket(member, permission, bucket) {
			return nil
		}
		return status.Errorf(codes.PermissionDenied, "Permission '%s' denied on resource '%s'.", permission, resource)
	}
	if err := e.guard.Check(iamcheck.Principal{Member: member}, permission, resource, []string{"datasets", "topics", "locations", "buckets"}); err != nil {
		return err.GRPC()
	}
	return nil
}
