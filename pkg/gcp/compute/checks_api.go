package compute

import (
	"context"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

type healthChecks struct {
	computepb.UnimplementedHealthChecksServer
	s *Service
}

func (x *healthChecks) Insert(_ context.Context, r *computepb.InsertHealthCheckRequest) (*computepb.Operation, error) {
	return x.s.healthChecks.insert(r.GetProject(), "", r.GetHealthCheckResource())
}
func (x *healthChecks) Get(_ context.Context, r *computepb.GetHealthCheckRequest) (*computepb.HealthCheck, error) {
	return x.s.healthChecks.get(r.GetProject(), "", r.GetHealthCheck())
}
func (x *healthChecks) List(_ context.Context, r *computepb.ListHealthChecksRequest) (*computepb.HealthCheckList, error) {
	items, err := x.s.healthChecks.list(r.GetProject(), "")
	return &computepb.HealthCheckList{Kind: proto.String("compute#healthCheckList"), Items: items}, err
}
func (x *healthChecks) Delete(_ context.Context, r *computepb.DeleteHealthCheckRequest) (*computepb.Operation, error) {
	return x.s.healthChecks.delete(r.GetProject(), "", r.GetHealthCheck())
}
func (x *healthChecks) Patch(ctx context.Context, r *computepb.PatchHealthCheckRequest) (*computepb.Operation, error) {
	return x.s.healthChecks.patch(ctx, r.GetProject(), "", r.GetHealthCheck(), r.GetHealthCheckResource())
}
func (x *healthChecks) Update(_ context.Context, r *computepb.UpdateHealthCheckRequest) (*computepb.Operation, error) {
	return x.s.healthChecks.update(r.GetProject(), "", r.GetHealthCheck(), r.GetHealthCheckResource(), false)
}

type regionHealthChecks struct {
	computepb.UnimplementedRegionHealthChecksServer
	s *Service
}

func (x *regionHealthChecks) Insert(_ context.Context, r *computepb.InsertRegionHealthCheckRequest) (*computepb.Operation, error) {
	return x.s.healthChecks.insert(r.GetProject(), r.GetRegion(), r.GetHealthCheckResource())
}
func (x *regionHealthChecks) Get(_ context.Context, r *computepb.GetRegionHealthCheckRequest) (*computepb.HealthCheck, error) {
	return x.s.healthChecks.get(r.GetProject(), r.GetRegion(), r.GetHealthCheck())
}
func (x *regionHealthChecks) List(_ context.Context, r *computepb.ListRegionHealthChecksRequest) (*computepb.HealthCheckList, error) {
	items, err := x.s.healthChecks.list(r.GetProject(), r.GetRegion())
	return &computepb.HealthCheckList{Kind: proto.String("compute#healthCheckList"), Items: items}, err
}
func (x *regionHealthChecks) Delete(_ context.Context, r *computepb.DeleteRegionHealthCheckRequest) (*computepb.Operation, error) {
	return x.s.healthChecks.delete(r.GetProject(), r.GetRegion(), r.GetHealthCheck())
}
func (x *regionHealthChecks) Patch(ctx context.Context, r *computepb.PatchRegionHealthCheckRequest) (*computepb.Operation, error) {
	return x.s.healthChecks.patch(ctx, r.GetProject(), r.GetRegion(), r.GetHealthCheck(), r.GetHealthCheckResource())
}
func (x *regionHealthChecks) Update(_ context.Context, r *computepb.UpdateRegionHealthCheckRequest) (*computepb.Operation, error) {
	return x.s.healthChecks.update(r.GetProject(), r.GetRegion(), r.GetHealthCheck(), r.GetHealthCheckResource(), false)
}

type sslPolicies struct {
	computepb.UnimplementedSslPoliciesServer
	s *Service
}

func (x *sslPolicies) Insert(_ context.Context, r *computepb.InsertSslPolicyRequest) (*computepb.Operation, error) {
	return x.s.sslPolicies.insert(r.GetProject(), "", r.GetSslPolicyResource())
}
func (x *sslPolicies) Get(_ context.Context, r *computepb.GetSslPolicyRequest) (*computepb.SslPolicy, error) {
	return x.s.sslPolicies.get(r.GetProject(), "", r.GetSslPolicy())
}
func (x *sslPolicies) List(_ context.Context, r *computepb.ListSslPoliciesRequest) (*computepb.SslPoliciesList, error) {
	items, err := x.s.sslPolicies.list(r.GetProject(), "")
	return &computepb.SslPoliciesList{Kind: proto.String("compute#sslPoliciesList"), Items: items}, err
}
func (x *sslPolicies) Delete(_ context.Context, r *computepb.DeleteSslPolicyRequest) (*computepb.Operation, error) {
	return x.s.sslPolicies.delete(r.GetProject(), "", r.GetSslPolicy())
}
func (x *sslPolicies) Patch(_ context.Context, r *computepb.PatchSslPolicyRequest) (*computepb.Operation, error) {
	return x.s.sslPolicies.updateWith(r.GetProject(), "", r.GetSslPolicy(), r.GetSslPolicyResource(), true, mergeSSLPolicyPatch)
}
func (x *sslPolicies) ListAvailableFeatures(_ context.Context, r *computepb.ListAvailableFeaturesSslPoliciesRequest) (*computepb.SslPoliciesListAvailableFeaturesResponse, error) {
	return availableSSLFeatures()
}

type regionSslPolicies struct {
	computepb.UnimplementedRegionSslPoliciesServer
	s *Service
}

func (x *regionSslPolicies) Insert(_ context.Context, r *computepb.InsertRegionSslPolicyRequest) (*computepb.Operation, error) {
	return x.s.sslPolicies.insert(r.GetProject(), r.GetRegion(), r.GetSslPolicyResource())
}
func (x *regionSslPolicies) Get(_ context.Context, r *computepb.GetRegionSslPolicyRequest) (*computepb.SslPolicy, error) {
	return x.s.sslPolicies.get(r.GetProject(), r.GetRegion(), r.GetSslPolicy())
}
func (x *regionSslPolicies) List(_ context.Context, r *computepb.ListRegionSslPoliciesRequest) (*computepb.SslPoliciesList, error) {
	items, err := x.s.sslPolicies.list(r.GetProject(), r.GetRegion())
	return &computepb.SslPoliciesList{Kind: proto.String("compute#sslPoliciesList"), Items: items}, err
}
func (x *regionSslPolicies) Delete(_ context.Context, r *computepb.DeleteRegionSslPolicyRequest) (*computepb.Operation, error) {
	return x.s.sslPolicies.delete(r.GetProject(), r.GetRegion(), r.GetSslPolicy())
}
func (x *regionSslPolicies) Patch(_ context.Context, r *computepb.PatchRegionSslPolicyRequest) (*computepb.Operation, error) {
	return x.s.sslPolicies.updateWith(r.GetProject(), r.GetRegion(), r.GetSslPolicy(), r.GetSslPolicyResource(), true, mergeSSLPolicyPatch)
}
func (x *regionSslPolicies) ListAvailableFeatures(_ context.Context, r *computepb.ListAvailableFeaturesRegionSslPoliciesRequest) (*computepb.SslPoliciesListAvailableFeaturesResponse, error) {
	return availableSSLFeatures()
}
