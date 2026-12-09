package edge

import (
	"context"
	"net"
	"net/http"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// VPCEndpointLookup finds a VPC endpoint by id, in the request's region.
type VPCEndpointLookup func(region, id string) (awslocal.VPCEndpoint, bool)

// SetVPCEndpoints makes a request to a VPC endpoint's own name
// (awslocal.SplitVPCEndpointHost) carry the endpoint, for IAM's
// aws:SourceVpce and aws:SourceVpc, the endpoint's policy and S3 access points
// that take only VPC traffic.
func (e *Edge) SetVPCEndpoints(lookup VPCEndpointLookup) { e.vpceLookup = lookup }

func (e *Edge) withVPCEndpoint(ctx context.Context, r *http.Request, region string) context.Context {
	if e.vpceLookup == nil {
		return ctx
	}
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	id, _, ok := awslocal.SplitVPCEndpointHost(strings.ToLower(host))
	if !ok {
		return ctx
	}
	if ep, found := e.vpceLookup(region, id); found {
		return awslocal.WithVPCEndpoint(ctx, ep)
	}
	return ctx
}
