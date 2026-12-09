package apigateway

import (
	"context"
	"crypto/x509"
	"fmt"
	"math/rand/v2"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/6cclab/stackyard/pkg/aws/apigateway/internal/gateway"
	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// PrivateTargets is what a VPC link integration points at: the load
// balancers and Cloud Map services that aws-local runs. Without it, a
// private integration is sent to its URI over the private-address rule.
type PrivateTargets interface {
	// ListenerByARN finds a load balancer listener.
	ListenerByARN(arn string) (Listener, bool)
	// BalancerListeners lists a load balancer's listeners.
	BalancerListeners(loadBalancerARN string) []Listener
	// CloudMapInstances lists the instances of a Cloud Map service that
	// answer: the healthy ones when the service checks health.
	CloudMapInstances(ctx context.Context, serviceARN string) ([]Instance, error)
}

// Listener is a load balancer listener on this machine.
type Listener struct {
	ARN, LoadBalancerARN string
	// Port is the port the listener was created with; Address is where it
	// listens here (host:port).
	Port    int
	Address string
	// Secure is a listener that speaks TLS (HTTPS or TLS).
	Secure bool
}

// Instance is a registered Cloud Map instance.
type Instance struct {
	ID   string
	Host string
	Port int
}

// privateError is a private integration that the API's configuration can't
// reach: the gateway answers it as a configuration error, not a failed call.
type privateError struct{ msg string }

func (e *privateError) Error() string { return e.msg }

func privateFailure(format string, args ...any) error {
	return &privateError{fmt.Sprintf(format, args...)}
}

// uriPort is the port of a URL: the one it names, else its scheme's.
func uriPort(u *url.URL) int {
	if p := u.Port(); p != "" {
		n, _ := strconv.Atoi(p)
		return n
	}
	if u.Scheme == "https" {
		return 443
	}
	return 80
}

// listenerOnPort is the listener of a load balancer that takes a port.
func listenerOnPort(listeners []Listener, port int) (Listener, bool) {
	i := slices.IndexFunc(listeners, func(l Listener) bool { return l.Port == port })
	if i < 0 {
		return Listener{}, false
	}
	return listeners[i], true
}

// pickInstance chooses one instance with a random number in [0, 1). The
// instances are put in ID order first, so a fixed number picks the same one.
func pickInstance(instances []Instance, random func() float64) (Instance, bool) {
	if len(instances) == 0 {
		return Instance{}, false
	}
	sorted := slices.Clone(instances)
	slices.SortFunc(sorted, func(a, b Instance) int { return strings.Compare(a.ID, b.ID) })
	i := int(random() * float64(len(sorted)))
	return sorted[min(max(i, 0), len(sorted)-1)], true
}

// privateKind says what an HTTP API private integration's URI names: a
// listener of a load balancer ("listener"), a Cloud Map service ("cloudmap"),
// or neither.
func privateKind(uri string) string {
	a, err := awslocal.ParseARN(uri)
	switch {
	case err != nil:
		return ""
	case a.Service == "elasticloadbalancing" && strings.HasPrefix(a.Resource, "listener/"):
		return "listener"
	case a.Service == "servicediscovery" && strings.HasPrefix(a.Resource, "service/"):
		return "cloudmap"
	}
	return ""
}

var (
	systemRootsOnce sync.Once
	systemRoots     *x509.CertPool
)

// trustedRoots is the pool an integration of an account's API checks server
// certificates against: the system roots and the account's ACM CA, as ACM
// certificates are publicly trusted in AWS. nil means the system roots.
func (s *Service) trustedRoots(account string) *x509.CertPool {
	systemRootsOnce.Do(func() {
		systemRoots, _ = x509.SystemCertPool()
		if systemRoots == nil {
			systemRoots = x509.NewCertPool()
		}
	})
	if s.opts.TrustedRoots == nil {
		return nil
	}
	extra := s.opts.TrustedRoots(account)
	if len(extra) == 0 {
		return nil
	}
	pool := systemRoots.Clone()
	for _, c := range extra {
		pool.AddCert(c)
	}
	return pool
}

// withTLS sets how requests of an account's API check HTTPS targets: against
// the trusted roots, or not at all when the integration's tlsConfig says so.
func (s *Service) withTLS(ctx context.Context, account string, integration doc) context.Context {
	insecure, _ := obj(integration, "tlsConfig")["insecureSkipVerification"].(bool)
	return gateway.WithTLS(ctx, s.trustedRoots(account), insecure)
}

func (s *Service) privateTargets() PrivateTargets {
	if s.opts.Targets == nil {
		return nil
	}
	return s.opts.Targets()
}

func (s *Service) random() float64 {
	if s.opts.Rand != nil {
		return s.opts.Rand()
	}
	return rand.Float64()
}

// restVPCLink says where a REST integration through a VPC link connects: the
// listener of the link's load balancer whose port the integration's URI
// names. ctx is unchanged when there are no load balancers to resolve.
func (inv *invocation) restVPCLink(ctx context.Context, link doc, rawURL string) (context.Context, error) {
	targets := inv.s.privateTargets()
	if targets == nil {
		return ctx, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ctx, err
	}
	nlb := ""
	if arns := strList(link, "targetArns"); len(arns) > 0 {
		nlb = arns[0]
	}
	l, ok := listenerOnPort(targets.BalancerListeners(nlb), uriPort(u))
	if !ok {
		return ctx, privateFailure("the VPC link %s has no listener on port %d of the load balancer %s", str(link, "id"), uriPort(u), nlb)
	}
	return gateway.WithDial(ctx, l.Address, ""), nil
}

// httpPrivateTarget resolves an HTTP API private integration's URI when it
// names a load balancer listener or a Cloud Map service. It returns the URL
// to call, and a function that makes a request's context send its connection
// there. A URI that is a URL is returned as it is.
func (inv *httpInvocation) httpPrivateTarget(ctx context.Context, integration doc, uri string) (string, func(context.Context) context.Context, error) {
	same := func(c context.Context) context.Context { return c }
	kind := privateKind(uri)
	if kind == "" {
		if !strings.HasPrefix(uri, "http://") && !strings.HasPrefix(uri, "https://") {
			return "", same, privateFailure("the private integration's URI %q is neither an http or https URL, a load balancer listener ARN nor a Cloud Map service ARN", uri)
		}
		return uri, same, nil
	}
	targets := inv.s.privateTargets()
	if targets == nil {
		return "", same, privateFailure("the private integration's URI %q is a load balancer or Cloud Map ARN, which aws-local can't resolve: use the address of the target as an http or https URL", uri)
	}
	serverName := str(obj(integration, "tlsConfig"), "serverNameToVerify")
	dialTo := func(address string) func(context.Context) context.Context {
		return func(c context.Context) context.Context { return gateway.WithDial(c, address, serverName) }
	}
	if kind == "listener" {
		l, ok := targets.ListenerByARN(uri)
		if !ok {
			return "", same, privateFailure("the listener %s doesn't exist", uri)
		}
		scheme := "http"
		if l.Secure {
			scheme = "https"
		}
		if serverName != "" {
			return scheme + "://" + l.Address, dialTo(l.Address), nil
		}
		return scheme + "://" + l.Address, same, nil
	}
	instances, err := targets.CloudMapInstances(ctx, uri)
	if err != nil {
		return "", same, privateFailure("the Cloud Map service %s: %v", uri, err)
	}
	instance, ok := pickInstance(instances, inv.s.random)
	if !ok {
		return "", same, privateFailure("the Cloud Map service %s has no healthy instance with AWS_INSTANCE_IPV4 and AWS_INSTANCE_PORT", uri)
	}
	address := net.JoinHostPort(instance.Host, strconv.Itoa(instance.Port))
	if serverName != "" {
		return "https://" + address, dialTo(address), nil
	}
	return "http://" + address, same, nil
}
