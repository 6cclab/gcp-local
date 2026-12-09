package gcp

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/6cclab/stackyard/pkg/gcp/gateway"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/hierarchy"
	"github.com/6cclab/stackyard/pkg/gcp/iam"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/oidc"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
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

	mu      sync.Mutex
	connTok map[string]connectorToken
}

// connectorToken is an access token a workflow's connector calls carry.
type connectorToken struct {
	token   string
	expires time.Time
}

func newEnforcement(cfg *gcplocal.Config, store *storage.Service, accounts *iam.Service, hier *hierarchy.Store, enabled func(string, string) (bool, error)) *enforcement {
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
	if !cfg.ServiceUsage.Enforce {
		enabled = nil
	}
	if !e.on && enabled == nil {
		return e
	}
	e.guard = iamcheck.New(iamcheck.Options{
		StateDir: cfg.StateDir, Tokens: e.tokens, Account: accounts.Account, Bucket: store.BucketPolicy,
		CustomRoleHas: accounts.CustomRoleHas, DenyPolicies: accounts.DenyPolicies,
		Hierarchy: hier, ServiceEnabled: enabled, SkipIAM: !e.on,
	})
	if !e.on {
		return e
	}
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
	if e.guard == nil || h == nil {
		return h
	}
	return e.guard.Wrap(h)
}

// wrapAPI guards a service whose API is proto-based and whose port also
// serves its shared IAM policy methods (prefix is the permission prefix of
// the API: "spanner", "cloudfunctions").
func (e *enforcement) wrapAPI(h http.Handler, prefix string) http.Handler {
	if e.guard == nil || h == nil {
		return h
	}
	return e.guard.WrapAPI(h, prefix)
}

// api returns the guard of a service's Admin API only, for a port that also
// serves what the guard must not touch (calling a function, pushed events,
// the Docker registry). Nil when enforcement is off.
func (e *enforcement) api(prefix string) func(http.Handler) http.Handler {
	if e.guard == nil {
		return nil
	}
	return func(h http.Handler) http.Handler { return e.guard.WrapAPI(h, prefix) }
}

// routes guards a service that passes REST requests to an emulator: the
// services' proto annotations say which method a request is.
func (e *enforcement) routes(h http.Handler, prefix string, services ...string) (http.Handler, error) {
	if e.guard == nil || h == nil {
		return h, nil
	}
	var sds []protoreflect.ServiceDescriptor
	for _, name := range services {
		d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(name))
		if err != nil {
			return nil, fmt.Errorf("guard %s: %w", name, err)
		}
		sds = append(sds, d.(protoreflect.ServiceDescriptor))
	}
	routes, err := iamcheck.Routes(sds...)
	if err != nil {
		return nil, err
	}
	return e.guard.WrapRoutes(h, prefix, routes), nil
}

// dns guards Cloud DNS.
func (e *enforcement) dns(h http.Handler) http.Handler {
	if e.guard == nil || h == nil {
		return h
	}
	return e.guard.WrapDNS(h)
}

// bigquery guards BigQuery.
func (e *enforcement) bigquery(h http.Handler) http.Handler {
	if e.guard == nil || h == nil {
		return h
	}
	return e.guard.WrapBigQuery(h)
}

// workflowToken gives a workflow's connector calls an access token for its
// service account (projects/P/serviceAccounts/EMAIL), so the services they
// reach check them as that account. Nil when enforcement is off.
func (e *enforcement) workflowToken() func(account string) (string, error) {
	if !e.on {
		return nil
	}
	return func(account string) (string, error) {
		_, email, ok := strings.Cut(account, "/serviceAccounts/")
		if !ok {
			email = account
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if t, ok := e.connTok[email]; ok && time.Now().Add(time.Minute).Before(t.expires) {
			return t.token, nil
		}
		token, expires, err := e.tokens.Issue(email, iamcheck.TokenLifetime)
		if err != nil {
			return "", err
		}
		if e.connTok == nil {
			e.connTok = map[string]connectorToken{}
		}
		e.connTok[email] = connectorToken{token, expires}
		return token, nil
	}
}

// storage guards Cloud Storage.
func (e *enforcement) storage(h http.Handler) http.Handler {
	if e.guard == nil {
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

func (e *enforcement) usageOnly(h http.Handler, service string, pathProject bool) http.Handler {
	if h == nil || e.guard == nil {
		return h
	}
	return e.guard.WrapServiceUsageOnly(h, service, pathProject)
}
