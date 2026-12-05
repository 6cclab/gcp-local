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

	"gcp-local/pkg/gcp/iamcheck"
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
	if client == nil {
		client = &http.Client{}
	}
	out := *client
	base := out.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	endpoint, _ := url.Parse(s.opts.BaseURL)
	out.Transport = internalTransport(func(r *http.Request) (*http.Response, error) {
		req := r.Clone(r.Context())
		req.Header.Del(internalHeader)
		host := req.URL.Hostname()
		if endpoint != nil && req.URL.Port() == endpoint.Port() &&
			(req.URL.Host == endpoint.Host || host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".localhost")) {
			req.Header.Set(internalHeader, s.internalKey)
			if strings.HasSuffix(host, ".localhost") {
				req.Host = req.URL.Host
				copy := *req.URL
				copy.Host = endpoint.Host
				req.URL = &copy
			}
		}
		return base.RoundTrip(req)
	})
	return &out
}

func (s *Service) allowIngress(r *http.Request, ingress runpb.IngressTraffic) bool {
	if ingress != runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_ONLY &&
		ingress != runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER {
		return true
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(internalHeader)), []byte(s.internalKey)) == 1 {
		return true
	}
	lb, _ := r.Context().Value(loadBalancerKey{}).(bool)
	return lb && ingress == runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER
}

func ingressNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=UTF-8")
	w.WriteHeader(http.StatusNotFound)
	w.Write([]byte("<!DOCTYPE html><html lang=en><meta charset=utf-8><title>Error 404 (Not Found)!!1</title><p><b>404.</b> <ins>That’s an error.</ins><p>The requested URL was not found on this server. <ins>That’s all we know.</ins>"))
}

func (s *Service) verifyInvoker(r *http.Request, n serviceName, svc *runpb.Service) bool {
	guard := s.opts.Invoker
	if guard == nil || svc.InvokerIamDisabled || guard.Check(iamcheck.Principal{}, "run.routes.invoke", n.String(), []string{"services"}) == nil {
		return true
	}
	token := iamcheck.BearerToken(r)
	if forwarded := r.Header.Get("X-Serverless-Authorization"); forwarded != "" {
		token = strings.TrimSpace(strings.TrimPrefix(forwarded, "Bearer "))
	}
	audiences := append(slices.Clone(svc.CustomAudiences), svc.Uri, hostURL(s.opts.BaseURL, n))
	if s.opts.IDTokens == nil {
		return false
	}
	for _, aud := range audiences {
		if aud == "" {
			continue
		}
		if claims, err := s.opts.IDTokens.VerifyOIDC(token, aud); err == nil && claims.Email != "" {
			return guard.Check(iamcheck.Principal{Member: "serviceAccount:" + claims.Email}, "run.routes.invoke", n.String(), []string{"services"}) == nil
		}
	}
	return false
}

func newInternalKey() string { return rand.Text() }

const containerInvocationPrefix = "/_gcp-local/run/"

// ContainerEndpoint returns the internal invocation base URL for a managed container.
func ContainerEndpoint(base, key string) string {
	return strings.TrimSuffix(base, "/") + containerInvocationPrefix + key
}

func (s *Service) containerInvocation(r *http.Request) *http.Request {
	rest, ok := strings.CutPrefix(r.URL.Path, containerInvocationPrefix)
	if !ok {
		return nil
	}
	key, path, ok := strings.Cut(rest, "/")
	if !ok || subtle.ConstantTimeCompare([]byte(key), []byte(s.internalKey)) != 1 {
		return nil
	}
	req := r.Clone(r.Context())
	req.URL.Path = "/" + path
	req.URL.RawPath = ""
	req.RequestURI = req.URL.RequestURI()
	req.Header.Set(internalHeader, s.internalKey)
	return req
}
