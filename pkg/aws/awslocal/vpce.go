package awslocal

import (
	"context"
	"regexp"
	"strings"
)

// A request reaches a service "through" a VPC endpoint when it is sent to the
// endpoint's own name: the host
//
//	vpce-ID.SERVICE.REGION.vpce.localhost
//
// (S3 puts a bucket or access point label in front: NAME.vpce-ID.s3.REGION.vpce.localhost).
// aws-local doesn't see which container or VPC a request leaves from, so the
// name is the only signal. A request to the plain host isn't through an endpoint.

// VPCEndpoint is the VPC endpoint a request came through.
type VPCEndpoint struct {
	ID, VPC string
	// Policy is the endpoint's policy document; empty is the default, full access.
	Policy string
}

type vpceKey struct{}

// WithVPCEndpoint returns ctx marked as arriving through ep.
func WithVPCEndpoint(ctx context.Context, ep VPCEndpoint) context.Context {
	return context.WithValue(ctx, vpceKey{}, ep)
}

// VPCEndpointFrom is the endpoint a request came through, if any.
func VPCEndpointFrom(ctx context.Context) (VPCEndpoint, bool) {
	ep, ok := ctx.Value(vpceKey{}).(VPCEndpoint)
	return ep, ok
}

var vpceLabel = regexp.MustCompile(`^vpce-[0-9a-z]+$`)

const vpceSuffix = ".vpce.localhost"

// SplitVPCEndpointHost finds the endpoint id in a hostname (lowercase, no port)
// and returns the host without it and without the .vpce.localhost suffix:
// "queue.vpce-0a1.s3.us-east-1.vpce.localhost" gives "vpce-0a1" and
// "queue.s3.us-east-1".
func SplitVPCEndpointHost(host string) (id, rest string, ok bool) {
	trimmed, found := strings.CutSuffix(host, vpceSuffix)
	if !found {
		return "", "", false
	}
	labels := strings.Split(trimmed, ".")
	for i, label := range labels {
		if vpceLabel.MatchString(label) {
			return label, strings.Join(append(labels[:i:i], labels[i+1:]...), "."), true
		}
	}
	return "", "", false
}
