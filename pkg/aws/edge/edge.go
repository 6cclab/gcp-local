// Package edge is aws-local's single port. Every AWS SDK can send all its
// services to one endpoint (AWS_ENDPOINT_URL), so the edge works out which
// service a request is for and who it acts as, then hands it on:
//
//  1. X-Amz-Target names a JSON protocol operation: "AmazonSQS.SendMessage".
//  2. Otherwise, the SigV4 credential scope names the service it was signed for.
//  3. An unsigned form with an Action (STS AssumeRoleWithWebIdentity, which
//     needs no credentials) goes to the service that has that action.
//  4. Unsigned Docker Registry requests go to ECR.
//  5. Anything else is S3: path-style or virtual-hosted requests, presigned
//     URLs, and unsigned reads of public objects.
package edge

import (
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/registry"
)

// Edge routes requests to services.
type Edge struct {
	creds          *awslocal.Credentials
	defaultRegion  string
	signatureClock func() time.Time
	authorizer     func(*http.Request, string) protocol.Authorizer
	vpceLookup     VPCEndpointLookup

	targets  map[string]string // X-Amz-Target prefix -> service
	services map[string]http.Handler
	actions  map[string]string // unsigned awsQuery action -> service
	console  http.Handler
	registry http.Handler
	disabled []string
	hosts    []hostRoute
	paths    []pathRoute
}

type hostRoute struct {
	match   func(string) bool
	handler http.Handler
}

type pathRoute struct {
	prefix  string
	match   func(path string) bool
	handler http.Handler
}

// HandleHost routes matching hostnames before service routing. The match
// receives a lowercase hostname without a port.
func (e *Edge) HandleHost(match func(host string) bool, h http.Handler) {
	e.hosts = append(e.hosts, hostRoute{match, h})
}

// HandlePathPrefix routes a local path prefix before the console.
func (e *Edge) HandlePathPrefix(prefix string, h http.Handler) {
	e.paths = append(e.paths, pathRoute{prefix: prefix, handler: h})
}

// HandlePath routes requests whose path match accepts, before the console
// and service routing: for paths a prefix can't pick out, such as Cognito's
// /<poolId>/... (no S3 bucket name can be a pool ID) and API Gateway's
// /restapis/ID/STAGE/_user_request_/....
func (e *Edge) HandlePath(match func(path string) bool, h http.Handler) {
	e.paths = append(e.paths, pathRoute{match: match, handler: h})
}

// New returns an edge that resolves callers through creds (may be nil in
// tests) and puts unscoped requests in defaultRegion.
func New(creds *awslocal.Credentials, defaultRegion string) *Edge {
	return &Edge{
		creds:         creds,
		defaultRegion: defaultRegion,
		targets:       map[string]string{},
		services:      map[string]http.Handler{},
		actions:       map[string]string{},
	}
}

// Handle serves a service, by its SigV4 signing name. A handler that serves
// a JSON protocol also lists its X-Amz-Target prefixes.
func (e *Edge) Handle(service string, h http.Handler, targetPrefixes ...string) {
	e.services[service] = h
	for _, p := range targetPrefixes {
		e.targets[p] = service
	}
}

// UnsignedActions routes unsigned awsQuery requests with these actions to service.
func (e *Edge) UnsignedActions(service string, actions ...string) {
	for _, a := range actions {
		e.actions[a] = service
	}
}

// Disable makes a service answer as turned off.
func (e *Edge) Disable(service string) { e.disabled = append(e.disabled, service) }

// Console serves the console and its API under awslocal.ConsolePrefix, and its
// built files under awslocal.AssetPrefix.
func (e *Edge) Console(h http.Handler) { e.console = h }

// Registry serves unsigned Docker Registry requests with ECR.
func (e *Edge) Registry(h http.Handler) { e.registry = h }

func isRegistryRequest(r *http.Request) bool {
	if strings.HasPrefix(strings.ToUpper(r.Header.Get("Authorization")), "AWS") || r.URL.Query().Has("X-Amz-Credential") {
		return false
	}
	if r.URL.Path == "/v2/" {
		return true
	}
	_, ok := registry.ParsePath(r.URL.Path)
	return ok
}

// Route names the service a request is for, and whether it came from a JSON
// target (which decides the shape of a "not emulated" error).
func (e *Edge) Route(r *http.Request) (service string, viaTarget bool) {
	if target := r.Header.Get("X-Amz-Target"); target != "" {
		prefix, _, _ := strings.Cut(target, ".")
		if s, ok := e.targets[prefix]; ok {
			return s, true
		}
		return prefix, true
	}
	if scope, ok := protocol.SigningScope(r); ok && scope.Service != "" {
		if scope.Service == "apigateway" && (r.URL.Path == "/v2" || strings.HasPrefix(r.URL.Path, "/v2/")) {
			return "apigatewayv2", false
		}
		// Directory buckets and Object Lambda access points sign with their
		// own names; S3 serves them.
		if scope.Service == "s3express" || scope.Service == "s3-object-lambda" {
			return "s3", false
		}
		return scope.Service, false
	}
	if strings.HasPrefix(r.URL.Path, "/2013-04-01/") && e.services["route53"] != nil {
		return "route53", false
	}

	switch {
	// SSO OIDC posts JSON; an S3 browser upload to a bucket with one of
	// these names posts a form.
	case r.Method == http.MethodPost && e.services["sso-oidc"] != nil && strings.HasPrefix(r.Header.Get("Content-Type"), "application/json"):
		switch r.URL.Path {
		case "/client/register", "/device_authorization", "/token":
			return "sso-oidc", false
		}
	case r.Method == http.MethodGet:
		switch r.URL.Path {
		case "/aws-local/sso/start":
			if e.services["sso-oidc"] != nil {
				return "sso-oidc", false
			}
		case "/federation/credentials":
			if e.services["sso"] != nil && r.Header.Get("X-Amz-Sso_bearer_token") != "" {
				return "sso", false
			}
		}
	}

	if e.signatureClock != nil && r.URL.Query().Has("AWSAccessKeyId") {
		return "s3", false
	}
	if action := formAction(r); action != "" {
		if s, ok := e.actions[action]; ok {
			return s, false
		}
	}
	if e.registry != nil && isRegistryRequest(r) {
		return "ecr", false
	}
	return "s3", false
}

// formAction is the Action of an awsQuery form, without reading a body that
// isn't a form (an S3 upload).
func formAction(r *http.Request) string {
	if a := r.URL.Query().Get("Action"); a != "" {
		return a
	}
	if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return ""
	}
	if err := r.ParseForm(); err != nil {
		return ""
	}
	return r.PostForm.Get("Action")
}

// Caller works out the account, region and identity a request acts as. An
// access key aws-local issued (STS, IAM) acts as its identity; a 12-digit
// access key acts as the root of that account; any other key, or none, as
// the root of the default account.
func (e *Edge) Caller(r *http.Request) protocol.Caller {
	caller, _, _ := e.resolve(r)
	return caller
}

func (e *Edge) resolve(r *http.Request) (protocol.Caller, awslocal.Identity, bool) {
	scope, _ := protocol.SigningScope(r)
	if e.signatureClock != nil && scope.AccessKey == "" {
		scope.AccessKey = r.URL.Query().Get("AWSAccessKeyId")
	}
	region := scope.Region
	if !awslocal.ValidRegion(region) {
		region = e.defaultRegion
	}
	c := protocol.Caller{Region: region, AccessKey: scope.AccessKey}
	if e.creds != nil && scope.AccessKey != "" {
		if id, ok := e.creds.Lookup(scope.AccessKey); ok {
			c.Account, c.Arn, c.UserID = id.Account, id.Arn, id.UserID
			return c, id, true
		}
	}
	c.Account = awslocal.DefaultAccount
	if awslocal.ValidAccount(scope.AccessKey) {
		c.Account = scope.AccessKey
	}
	c.Arn = "arn:aws:iam::" + c.Account + ":root"
	c.UserID = c.Account
	return c, awslocal.Identity{AccessKey: scope.AccessKey}, false
}

func (e *Edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect || (r.URL.IsAbs() && !localS3ControlProxy(r)) {
		refuseProxy(w, r)
		return
	}
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.ToLower(host)
	for _, route := range e.hosts {
		if route.match(host) {
			route.handler.ServeHTTP(w, r)
			return
		}
	}
	for _, route := range e.paths {
		if route.match != nil && route.match(r.URL.Path) || route.match == nil && strings.HasPrefix(r.URL.Path, route.prefix) {
			route.handler.ServeHTTP(w, r)
			return
		}
	}
	if strings.HasPrefix(r.URL.Path, awslocal.ConsolePrefix) || r.URL.Path == strings.TrimSuffix(awslocal.ConsolePrefix, "/") || strings.HasPrefix(r.URL.Path, awslocal.AssetPrefix) {
		if e.console == nil {
			http.NotFound(w, r)
			return
		}
		e.console.ServeHTTP(w, r)
		return
	}
	service, viaTarget := e.Route(r)
	h, ok := e.services[service]
	if !ok || slices.Contains(e.disabled, service) {
		msg := "aws-local doesn't emulate " + service + "."
		if ok {
			msg = service + " is turned off in aws-local's config (disabled_services)."
		}
		err := protocol.Errorf(http.StatusNotImplemented, "NotImplemented", "%s", msg)
		if viaTarget {
			protocol.WriteJSONError(w, "application/x-amz-json-1.1", err)
		} else {
			protocol.WriteQueryError(w, "", err)
		}
		return
	}
	if service == "ecr" && !viaTarget && e.registry != nil && isRegistryRequest(r) {
		h = e.registry
	}
	e.serveService(w, r, service, h)
}

// ServiceHTTP gives a service-specific route the same caller, signature and IAM checks as a routed API.
func (e *Edge) ServiceHTTP(service string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { e.serveService(w, r, service, h) })
}

func (e *Edge) serveService(w http.ResponseWriter, r *http.Request, service string, h http.Handler) {
	caller, identity, issued := e.resolve(r)
	if e.signatureClock != nil {
		if failure := e.verify(r, service, identity, issued); failure != nil {
			writeSignatureError(w, r, service, failure)
			return
		}
	}
	ctx := e.withVPCEndpoint(protocol.WithCaller(r.Context(), caller), r, caller.Region)
	if e.authorizer != nil {
		if issued {
			ctx = awslocal.WithRequestSession(ctx, identity.AccessKey, identity.Session)
		}
		ctx = protocol.WithAuthorizer(ctx, e.authorizer(r.WithContext(ctx), service))
	}
	h.ServeHTTP(w, r.WithContext(ctx))
}

// refuseProxy answers a request sent to the edge as an HTTP proxy.
// `stackyard aws terraform` sets HTTPS_PROXY to the edge, so a call that would
// leave the machine (a provider block the override doesn't reach, a remote
// state read) fails here instead of reaching AWS. Go reports a refused
// CONNECT by its status text, so the explanation goes in the status line.
func refuseProxy(w http.ResponseWriter, r *http.Request) {
	host := strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f {
			return -1
		}
		return c
	}, r.Host)
	msg := fmt.Sprintf("aws-local blocked a call to %s: local runs can only reach aws-local", host)
	if r.Method != http.MethodConnect {
		protocol.WriteQueryError(w, "", protocol.Errorf(http.StatusForbidden, "AccessDenied", "%s.", msg))
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, msg, http.StatusForbidden)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	fmt.Fprintf(buf, "HTTP/1.1 403 %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", msg)
	buf.Flush()
}
