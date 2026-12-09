package run

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"cloud.google.com/go/run/apiv2/runpb"

	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

const internalHeader = "X-Gcp-Local-Run-Internal"

type loadBalancerKey struct{}

// LoadBalancer marks requests that the local load balancer routes in-process.
func LoadBalancer(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), loadBalancerKey{}, true)))
	})
}

type internalTransport func(*http.Request) (*http.Response, error)

func (f internalTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// InternalClient marks service-to-service traffic destined for the Run port.
func (s *Service) InternalClient(client *http.Client) *http.Client {
	return InternalClient(client, s.internalKey, s.opts.BaseURL)
}

// InternalClient marks requests to a local invocation endpoint.
func InternalClient(client *http.Client, key string, baseURLs ...string) *http.Client {
	if client == nil {
		client = &http.Client{}
	}
	out := *client
	base := out.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	var endpoints []*url.URL
	for _, baseURL := range baseURLs {
		if endpoint, err := url.Parse(baseURL); err == nil && endpoint.Host != "" {
			endpoints = append(endpoints, endpoint)
		}
	}
	out.Transport = internalTransport(func(r *http.Request) (*http.Response, error) {
		req := r.Clone(r.Context())
		req.Header.Del(internalHeader)
		host := req.URL.Hostname()
		for _, endpoint := range endpoints {
			if req.URL.Port() == endpoint.Port() &&
				(req.URL.Host == endpoint.Host || host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".localhost")) {
				req.Header.Set(internalHeader, key)
				if strings.HasSuffix(host, ".localhost") {
					req.Host = req.URL.Host
					copy := *req.URL
					copy.Host = endpoint.Host
					req.URL = &copy
				}
				break
			}
		}
		return base.RoundTrip(req)
	})
	return &out
}

// AllowsIngress checks a Cloud Run ingress setting against the request origin.
func AllowsIngress(r *http.Request, key string, ingress runpb.IngressTraffic) bool {
	if ingress != runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_ONLY &&
		ingress != runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER {
		return true
	}
	if IsInternal(r, key) {
		return true
	}
	return IsLoadBalancer(r) && ingress == runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER
}

// IsLoadBalancer reports whether the local load balancer forwarded the request.
func IsLoadBalancer(r *http.Request) bool {
	lb, _ := r.Context().Value(loadBalancerKey{}).(bool)
	return lb
}

func ingressNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=UTF-8")
	w.WriteHeader(http.StatusNotFound)
	w.Write([]byte("<!DOCTYPE html><html lang=en><meta charset=utf-8><title>Error 404 (Not Found)!!1</title><p><b>404.</b> <ins>That’s an error.</ins><p>The requested URL was not found on this server. <ins>That’s all we know.</ins>"))
}

func (s *Service) verifyInvoker(r *http.Request, n serviceName, svc *runpb.Service) bool {
	if svc.InvokerIamDisabled {
		return true
	}
	audiences := append(slices.Clone(svc.CustomAudiences), svc.Uri, hostURL(s.opts.BaseURL, n))
	return iamcheck.AllowsInvoker(r, s.opts.Invoker, s.opts.IDTokens, "run.routes.invoke", n.String(), "services", audiences...)
}

// IsInternal checks the credential attached to local service requests.
func IsInternal(r *http.Request, key string) bool {
	return key != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get(internalHeader)), []byte(key)) == 1
}

func newInternalKey() string { return rand.Text() }

const containerInvocationPrefix = "/_gcp-local/run/"

// ContainerEndpoint returns the internal invocation base URL for a managed container.
func ContainerEndpoint(base, key string) string {
	return strings.TrimSuffix(base, "/") + containerInvocationPrefix + key
}

func (s *Service) containerInvocation(r *http.Request) *http.Request {
	return ContainerInvocation(r, s.internalKey)
}

// ContainerInvocation unwraps an invocation from a managed container.
func ContainerInvocation(r *http.Request, internalKey string) *http.Request {
	rest, ok := strings.CutPrefix(r.URL.Path, containerInvocationPrefix)
	if !ok {
		return nil
	}
	key, path, ok := strings.Cut(rest, "/")
	if !ok || internalKey == "" || subtle.ConstantTimeCompare([]byte(key), []byte(internalKey)) != 1 {
		return nil
	}
	req := r.Clone(r.Context())
	req.URL.Path = "/" + path
	req.URL.RawPath = ""
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set(internalHeader, internalKey)
	return req
}
