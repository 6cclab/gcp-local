package stack

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/apigateway"
	"github.com/6cclab/stackyard/pkg/aws/elbv2"
	"github.com/6cclab/stackyard/pkg/aws/servicediscovery"
)

// privateTargets is what API Gateway's VPC link integrations resolve to: the
// listeners of aws-local's load balancers and its Cloud Map services. It is
// nil while neither is running, which sends the integration to its URI.
func (s *Stack) privateTargets() apigateway.PrivateTargets {
	t := privateTargets{}
	if lb, ok := Lookup[*elbv2.Service](s, elbv2.Name); ok && s.cfg.Enabled(elbv2.Name) {
		t.lb = lb
	}
	if cm, ok := Lookup[*servicediscovery.Service](s, "servicediscovery"); ok && s.cfg.Enabled("servicediscovery") {
		t.cloudMap = cm
	}
	if t.lb == nil && t.cloudMap == nil {
		return nil
	}
	return t
}

type privateTargets struct {
	lb       *elbv2.Service
	cloudMap *servicediscovery.Service
}

func (t privateTargets) listeners() []apigateway.Listener {
	if t.lb == nil {
		return nil
	}
	var out []apigateway.Listener
	for _, e := range t.lb.Endpoints() {
		scheme, address, _ := strings.Cut(e.URL, "://")
		out = append(out, apigateway.Listener{ARN: e.ListenerArn, LoadBalancerARN: e.LoadBalancerArn, Port: e.Port, Address: address,
			Secure: scheme == "https" || scheme == "tls"})
	}
	return out
}

func (t privateTargets) ListenerByARN(arn string) (apigateway.Listener, bool) {
	for _, l := range t.listeners() {
		if l.ARN == arn {
			return l, true
		}
	}
	return apigateway.Listener{}, false
}

func (t privateTargets) BalancerListeners(loadBalancerARN string) []apigateway.Listener {
	var out []apigateway.Listener
	for _, l := range t.listeners() {
		if l.LoadBalancerARN == loadBalancerARN {
			out = append(out, l)
		}
	}
	return out
}

func (t privateTargets) CloudMapInstances(ctx context.Context, serviceARN string) ([]apigateway.Instance, error) {
	if t.cloudMap == nil {
		return nil, nil
	}
	endpoints, err := t.cloudMap.Resolve(ctx, serviceARN)
	if err != nil {
		return nil, err
	}
	out := make([]apigateway.Instance, len(endpoints))
	for i, e := range endpoints {
		out[i] = apigateway.Instance{ID: e.ID, Host: e.Host, Port: e.Port}
	}
	return out, nil
}
