package servicediscovery_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	r53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
	sdk "github.com/aws/aws-sdk-go-v2/service/servicediscovery"
	"github.com/aws/aws-sdk-go-v2/service/servicediscovery/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/stack"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

type fixture struct {
	ctx context.Context
	cm  *sdk.Client
	r53 *route53.Client
}

func setup(t *testing.T) fixture {
	t.Helper()
	clock := awstest.NewClock()
	st, err := stack.Open(&awslocal.Config{StateDir: t.TempDir(), DefaultRegion: "us-east-1"}, stack.Options{Now: clock.Now, Runtime: containerstest.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(st.Edge)
	t.Cleanup(server.Close)
	st.SetEndpoint(server.URL)
	cfg := (&awstest.Stack{URL: server.URL}).Config()
	return fixture{t.Context(), sdk.NewFromConfig(cfg, withoutHostPrefix), route53.NewFromConfig(cfg)}
}

// withoutHostPrefix stops the SDK putting "data-" in front of the endpoint
// host for DiscoverInstances, which a local address can't resolve.
func withoutHostPrefix(o *sdk.Options) {
	o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("noHostPrefix", func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			return next.HandleInitialize(smithyhttp.DisableEndpointHostPrefix(ctx, true), in)
		}), middleware.Before)
	})
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func code(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return ""
}

// httpNamespace makes an HTTP namespace and returns its ID.
func (f fixture) httpNamespace(t *testing.T, name string) string {
	t.Helper()
	op := must[*sdk.CreateHttpNamespaceOutput](t)(f.cm.CreateHttpNamespace(f.ctx, &sdk.CreateHttpNamespaceInput{Name: aws.String(name)}))
	got := must[*sdk.GetOperationOutput](t)(f.cm.GetOperation(f.ctx, &sdk.GetOperationInput{OperationId: op.OperationId}))
	if got.Operation.Status != types.OperationStatusSuccess || got.Operation.Type != types.OperationTypeCreateNamespace {
		t.Fatalf("operation = %+v", got.Operation)
	}
	return got.Operation.Targets["NAMESPACE"]
}

func (f fixture) register(t *testing.T, service, id string, attrs map[string]string) {
	t.Helper()
	op := must[*sdk.RegisterInstanceOutput](t)(f.cm.RegisterInstance(f.ctx, &sdk.RegisterInstanceInput{ServiceId: aws.String(service), InstanceId: aws.String(id), Attributes: attrs}))
	got := must[*sdk.GetOperationOutput](t)(f.cm.GetOperation(f.ctx, &sdk.GetOperationInput{OperationId: op.OperationId}))
	if got.Operation.Status != types.OperationStatusSuccess {
		t.Fatalf("register operation = %+v", got.Operation)
	}
}

func instanceIDs(list []types.HttpInstanceSummary) []string {
	var out []string
	for _, i := range list {
		out = append(out, aws.ToString(i.InstanceId))
	}
	return out
}

func TestHTTPNamespaceServiceAndInstances(t *testing.T) {
	f := setup(t)
	ns := f.httpNamespace(t, "shop")

	got := must[*sdk.GetNamespaceOutput](t)(f.cm.GetNamespace(f.ctx, &sdk.GetNamespaceInput{Id: &ns}))
	if got.Namespace.Type != types.NamespaceTypeHttp || aws.ToString(got.Namespace.Name) != "shop" ||
		got.Namespace.Properties.HttpProperties == nil || aws.ToString(got.Namespace.Properties.HttpProperties.HttpName) != "shop" {
		t.Fatalf("namespace = %+v", got.Namespace)
	}
	if _, err := f.cm.CreateHttpNamespace(f.ctx, &sdk.CreateHttpNamespaceInput{Name: aws.String("shop")}); code(err) != "NamespaceAlreadyExists" {
		t.Errorf("a second namespace with the name: %v", err)
	}

	svc := must[*sdk.CreateServiceOutput](t)(f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String("orders"), NamespaceId: &ns,
		HealthCheckCustomConfig: &types.HealthCheckCustomConfig{FailureThreshold: aws.Int32(2)}, Tags: []types.Tag{{Key: aws.String("team"), Value: aws.String("a")}}}))
	id := aws.ToString(svc.Service.Id)
	// A custom health check's failure threshold is always 1, whatever is asked.
	if got := svc.Service.HealthCheckCustomConfig; got == nil || aws.ToInt32(got.FailureThreshold) != 1 {
		t.Errorf("custom health check = %+v", got)
	}
	if !strings.HasPrefix(id, "srv-") || svc.Service.Type != types.ServiceTypeHttp || !strings.Contains(aws.ToString(svc.Service.Arn), ":service/"+id) {
		t.Fatalf("service = %+v", svc.Service)
	}
	if _, err := f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String("orders"), NamespaceId: &ns}); code(err) != "ServiceAlreadyExists" {
		t.Errorf("a second service with the name: %v", err)
	}
	if _, err := f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String("x"), NamespaceId: aws.String("ns-nope")}); code(err) != "NamespaceNotFound" {
		t.Errorf("a service in a missing namespace: %v", err)
	}
	if _, err := f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String("dns"), NamespaceId: &ns,
		DnsConfig: &types.DnsConfig{DnsRecords: []types.DnsRecord{{Type: types.RecordTypeA, TTL: aws.Int64(10)}}}}); code(err) != "InvalidInput" {
		t.Errorf("DNS records in an HTTP namespace: %v", err)
	}

	f.register(t, id, "i-1", map[string]string{"AWS_INSTANCE_IPV4": "10.0.0.1", "AWS_INSTANCE_PORT": "80", "stage": "prod", "az": "a"})
	f.register(t, id, "i-2", map[string]string{"AWS_INSTANCE_IPV4": "10.0.0.2", "AWS_INSTANCE_PORT": "80", "stage": "prod", "az": "b", "AWS_INIT_HEALTH_STATUS": "UNHEALTHY"})
	f.register(t, id, "i-3", map[string]string{"AWS_INSTANCE_IPV4": "10.0.0.3", "AWS_INSTANCE_PORT": "80", "stage": "dev", "az": "b"})

	one := must[*sdk.GetServiceOutput](t)(f.cm.GetService(f.ctx, &sdk.GetServiceInput{Id: &id}))
	if aws.ToInt32(one.Service.InstanceCount) != 3 {
		t.Errorf("instance count = %d", aws.ToInt32(one.Service.InstanceCount))
	}
	instance := must[*sdk.GetInstanceOutput](t)(f.cm.GetInstance(f.ctx, &sdk.GetInstanceInput{ServiceId: &id, InstanceId: aws.String("i-1")}))
	if instance.Instance.Attributes["stage"] != "prod" {
		t.Errorf("instance = %+v", instance.Instance)
	}
	listed := must[*sdk.ListInstancesOutput](t)(f.cm.ListInstances(f.ctx, &sdk.ListInstancesInput{ServiceId: &id, MaxResults: aws.Int32(2)}))
	if len(listed.Instances) != 2 || listed.NextToken == nil {
		t.Fatalf("first page of instances = %+v", listed)
	}
	rest := must[*sdk.ListInstancesOutput](t)(f.cm.ListInstances(f.ctx, &sdk.ListInstancesInput{ServiceId: &id, MaxResults: aws.Int32(2), NextToken: listed.NextToken}))
	if len(rest.Instances) != 1 || rest.NextToken != nil {
		t.Errorf("last page of instances = %+v", rest)
	}

	discover := func(in sdk.DiscoverInstancesInput) *sdk.DiscoverInstancesOutput {
		in.NamespaceName, in.ServiceName = aws.String("shop"), aws.String("orders")
		return must[*sdk.DiscoverInstancesOutput](t)(f.cm.DiscoverInstances(f.ctx, &in))
	}
	if got := instanceIDs(discover(sdk.DiscoverInstancesInput{}).Instances); !slices.Equal(got, []string{"i-1", "i-3"}) {
		t.Errorf("healthy instances = %v", got)
	}
	if got := instanceIDs(discover(sdk.DiscoverInstancesInput{HealthStatus: types.HealthStatusFilterAll}).Instances); !slices.Equal(got, []string{"i-1", "i-2", "i-3"}) {
		t.Errorf("all instances = %v", got)
	}
	if got := instanceIDs(discover(sdk.DiscoverInstancesInput{HealthStatus: types.HealthStatusFilterUnhealthy}).Instances); !slices.Equal(got, []string{"i-2"}) {
		t.Errorf("unhealthy instances = %v", got)
	}
	if got := instanceIDs(discover(sdk.DiscoverInstancesInput{QueryParameters: map[string]string{"stage": "prod"}}).Instances); !slices.Equal(got, []string{"i-1"}) {
		t.Errorf("query = %v", got)
	}
	if got := instanceIDs(discover(sdk.DiscoverInstancesInput{OptionalParameters: map[string]string{"az": "b"}}).Instances); !slices.Equal(got, []string{"i-3"}) {
		t.Errorf("optional = %v", got)
	}
	if got := discover(sdk.DiscoverInstancesInput{MaxResults: aws.Int32(1), HealthStatus: types.HealthStatusFilterAll}).Instances; len(got) != 1 {
		t.Errorf("max results = %v", got)
	}
	first := discover(sdk.DiscoverInstancesInput{})
	if first.Instances[0].HealthStatus != types.HealthStatusHealthy || first.Instances[0].Attributes["az"] != "a" {
		t.Errorf("an instance summary = %+v", first.Instances[0])
	}

	// A change to the instances moves the revision.
	revision := must[*sdk.DiscoverInstancesRevisionOutput](t)(f.cm.DiscoverInstancesRevision(f.ctx, &sdk.DiscoverInstancesRevisionInput{NamespaceName: aws.String("shop"), ServiceName: aws.String("orders")}))
	if aws.ToInt64(revision.InstancesRevision) != aws.ToInt64(first.InstancesRevision) {
		t.Errorf("revision %d, discover reported %d", aws.ToInt64(revision.InstancesRevision), aws.ToInt64(first.InstancesRevision))
	}
	if _, err := f.cm.UpdateInstanceCustomHealthStatus(f.ctx, &sdk.UpdateInstanceCustomHealthStatusInput{ServiceId: &id, InstanceId: aws.String("i-2"), Status: types.CustomHealthStatusHealthy}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.cm.UpdateInstanceCustomHealthStatus(f.ctx, &sdk.UpdateInstanceCustomHealthStatusInput{ServiceId: &id, InstanceId: aws.String("i-1"), Status: types.CustomHealthStatusUnhealthy}); err != nil {
		t.Fatal(err)
	}
	if got := instanceIDs(discover(sdk.DiscoverInstancesInput{}).Instances); !slices.Equal(got, []string{"i-2", "i-3"}) {
		t.Errorf("healthy after the update = %v", got)
	}
	if after := must[*sdk.DiscoverInstancesRevisionOutput](t)(f.cm.DiscoverInstancesRevision(f.ctx, &sdk.DiscoverInstancesRevisionInput{NamespaceName: aws.String("shop"), ServiceName: aws.String("orders")})); aws.ToInt64(after.InstancesRevision) <= aws.ToInt64(revision.InstancesRevision) {
		t.Errorf("revision didn't move: %d", aws.ToInt64(after.InstancesRevision))
	}
	health := must[*sdk.GetInstancesHealthStatusOutput](t)(f.cm.GetInstancesHealthStatus(f.ctx, &sdk.GetInstancesHealthStatusInput{ServiceId: &id}))
	if health.Status["i-1"] != types.HealthStatusUnhealthy || health.Status["i-2"] != types.HealthStatusHealthy {
		t.Errorf("health status = %v", health.Status)
	}
	if got := discover(sdk.DiscoverInstancesInput{HealthStatus: types.HealthStatusFilterHealthyOrElseAll}).Instances; len(got) != 2 {
		t.Errorf("healthy or else all = %v", instanceIDs(got))
	}

	// Without a custom health check there is nothing to update.
	plain := must[*sdk.CreateServiceOutput](t)(f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String("plain"), NamespaceId: &ns}))
	f.register(t, aws.ToString(plain.Service.Id), "p-1", map[string]string{"AWS_INSTANCE_IPV4": "10.0.1.1"})
	if _, err := f.cm.UpdateInstanceCustomHealthStatus(f.ctx, &sdk.UpdateInstanceCustomHealthStatusInput{ServiceId: plain.Service.Id, InstanceId: aws.String("p-1"), Status: types.CustomHealthStatusHealthy}); code(err) != "CustomHealthNotFound" {
		t.Errorf("a health update on a service without a custom check: %v", err)
	}
	// A service that doesn't check health returns all its instances.
	if got := must[*sdk.DiscoverInstancesOutput](t)(f.cm.DiscoverInstances(f.ctx, &sdk.DiscoverInstancesInput{NamespaceName: aws.String("shop"), ServiceName: aws.String("plain")})); len(got.Instances) != 1 || got.Instances[0].HealthStatus != types.HealthStatusUnknown {
		t.Errorf("a service without health checks = %+v", got.Instances)
	}

	// Errors.
	if _, err := f.cm.GetInstance(f.ctx, &sdk.GetInstanceInput{ServiceId: &id, InstanceId: aws.String("nope")}); code(err) != "InstanceNotFound" {
		t.Errorf("a missing instance: %v", err)
	}
	if _, err := f.cm.DeregisterInstance(f.ctx, &sdk.DeregisterInstanceInput{ServiceId: &id, InstanceId: aws.String("nope")}); code(err) != "InstanceNotFound" {
		t.Errorf("deregistering a missing instance: %v", err)
	}
	if _, err := f.cm.DiscoverInstances(f.ctx, &sdk.DiscoverInstancesInput{NamespaceName: aws.String("nope"), ServiceName: aws.String("orders")}); code(err) != "NamespaceNotFound" {
		t.Errorf("discovering in a missing namespace: %v", err)
	}
	if _, err := f.cm.DiscoverInstances(f.ctx, &sdk.DiscoverInstancesInput{NamespaceName: aws.String("shop"), ServiceName: aws.String("nope")}); code(err) != "ServiceNotFound" {
		t.Errorf("discovering a missing service: %v", err)
	}
	if _, err := f.cm.DeleteService(f.ctx, &sdk.DeleteServiceInput{Id: &id}); code(err) != "ResourceInUse" {
		t.Errorf("deleting a service with instances: %v", err)
	}
	if _, err := f.cm.DeleteNamespace(f.ctx, &sdk.DeleteNamespaceInput{Id: &ns}); code(err) != "ResourceInUse" {
		t.Errorf("deleting a namespace with services: %v", err)
	}
	if _, err := f.cm.GetOperation(f.ctx, &sdk.GetOperationInput{OperationId: aws.String("nope")}); code(err) != "OperationNotFound" {
		t.Errorf("a missing operation: %v", err)
	}

	// Cleaning up.
	for _, i := range []string{"i-1", "i-2", "i-3"} {
		must[*sdk.DeregisterInstanceOutput](t)(f.cm.DeregisterInstance(f.ctx, &sdk.DeregisterInstanceInput{ServiceId: &id, InstanceId: aws.String(i)}))
	}
	for _, s := range []string{id, aws.ToString(plain.Service.Id)} {
		if s == aws.ToString(plain.Service.Id) {
			must[*sdk.DeregisterInstanceOutput](t)(f.cm.DeregisterInstance(f.ctx, &sdk.DeregisterInstanceInput{ServiceId: &s, InstanceId: aws.String("p-1")}))
		}
		must[*sdk.DeleteServiceOutput](t)(f.cm.DeleteService(f.ctx, &sdk.DeleteServiceInput{Id: &s}))
	}
	must[*sdk.DeleteNamespaceOutput](t)(f.cm.DeleteNamespace(f.ctx, &sdk.DeleteNamespaceInput{Id: &ns}))
	if _, err := f.cm.GetNamespace(f.ctx, &sdk.GetNamespaceInput{Id: &ns}); code(err) != "NamespaceNotFound" {
		t.Errorf("a deleted namespace: %v", err)
	}
}

func TestListsFiltersTagsAndOperations(t *testing.T) {
	f := setup(t)
	a, b := f.httpNamespace(t, "alpha"), f.httpNamespace(t, "beta")
	must[*sdk.CreatePrivateDnsNamespaceOutput](t)(f.cm.CreatePrivateDnsNamespace(f.ctx, &sdk.CreatePrivateDnsNamespaceInput{Name: aws.String("corp.local"), Vpc: aws.String("vpc-1")}))
	for _, n := range []struct{ ns, name string }{{a, "one"}, {a, "two"}, {b, "three"}} {
		must[*sdk.CreateServiceOutput](t)(f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String(n.name), NamespaceId: aws.String(n.ns)}))
	}

	names := func(out *sdk.ListNamespacesOutput) []string {
		var n []string
		for _, x := range out.Namespaces {
			n = append(n, aws.ToString(x.Name))
		}
		return n
	}
	list := func(filters ...types.NamespaceFilter) []string {
		return names(must[*sdk.ListNamespacesOutput](t)(f.cm.ListNamespaces(f.ctx, &sdk.ListNamespacesInput{Filters: filters})))
	}
	if got := list(); !slices.Equal(slices.Sorted(slices.Values(got)), []string{"alpha", "beta", "corp.local"}) {
		t.Errorf("namespaces = %v", got)
	}
	if got := list(types.NamespaceFilter{Name: types.NamespaceFilterNameType, Values: []string{"HTTP"}}); len(got) != 2 {
		t.Errorf("HTTP namespaces = %v", got)
	}
	if got := list(types.NamespaceFilter{Name: types.NamespaceFilterNameType, Values: []string{"DNS_PRIVATE"}}); !slices.Equal(got, []string{"corp.local"}) {
		t.Errorf("private DNS namespaces = %v", got)
	}
	if got := list(types.NamespaceFilter{Name: types.NamespaceFilterNameName, Values: []string{"al"}, Condition: types.FilterConditionBeginsWith}); !slices.Equal(got, []string{"alpha"}) {
		t.Errorf("namespaces beginning with al = %v", got)
	}
	if got := list(types.NamespaceFilter{Name: types.NamespaceFilterNameName, Values: []string{"alpha", "beta"}, Condition: types.FilterConditionIn}); len(got) != 2 {
		t.Errorf("namespaces in a list = %v", got)
	}
	if got := list(types.NamespaceFilter{Name: types.NamespaceFilterNameResourceOwner, Values: []string{"OTHER_ACCOUNTS"}}); len(got) != 0 {
		t.Errorf("another account's namespaces = %v", got)
	}

	services := must[*sdk.ListServicesOutput](t)(f.cm.ListServices(f.ctx, &sdk.ListServicesInput{Filters: []types.ServiceFilter{{Name: types.ServiceFilterNameNamespaceId, Values: []string{a}}}}))
	if len(services.Services) != 2 {
		t.Errorf("services in alpha = %d", len(services.Services))
	}
	if all := must[*sdk.ListServicesOutput](t)(f.cm.ListServices(f.ctx, &sdk.ListServicesInput{})); len(all.Services) != 3 {
		t.Errorf("services = %d", len(all.Services))
	}
	count := must[*sdk.GetNamespaceOutput](t)(f.cm.GetNamespace(f.ctx, &sdk.GetNamespaceInput{Id: &a}))
	if aws.ToInt32(count.Namespace.ServiceCount) != 2 {
		t.Errorf("service count = %d", aws.ToInt32(count.Namespace.ServiceCount))
	}
	if _, err := f.cm.ListNamespaces(f.ctx, &sdk.ListNamespacesInput{Filters: []types.NamespaceFilter{{Name: "BOGUS", Values: []string{"x"}}}}); code(err) != "InvalidInput" {
		t.Errorf("a bad filter name: %v", err)
	}

	// Tags on a namespace and a service, by ARN.
	arn := aws.ToString(count.Namespace.Arn)
	must[*sdk.TagResourceOutput](t)(f.cm.TagResource(f.ctx, &sdk.TagResourceInput{ResourceARN: &arn, Tags: []types.Tag{{Key: aws.String("env"), Value: aws.String("dev")}, {Key: aws.String("team"), Value: aws.String("x")}}}))
	must[*sdk.UntagResourceOutput](t)(f.cm.UntagResource(f.ctx, &sdk.UntagResourceInput{ResourceARN: &arn, TagKeys: []string{"team"}}))
	tags := must[*sdk.ListTagsForResourceOutput](t)(f.cm.ListTagsForResource(f.ctx, &sdk.ListTagsForResourceInput{ResourceARN: &arn}))
	if len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].Key) != "env" {
		t.Errorf("tags = %+v", tags.Tags)
	}
	svcARN := aws.ToString(services.Services[0].Arn)
	must[*sdk.TagResourceOutput](t)(f.cm.TagResource(f.ctx, &sdk.TagResourceInput{ResourceARN: &svcARN, Tags: []types.Tag{{Key: aws.String("k"), Value: aws.String("v")}}}))
	if tags := must[*sdk.ListTagsForResourceOutput](t)(f.cm.ListTagsForResource(f.ctx, &sdk.ListTagsForResourceInput{ResourceARN: &svcARN})); len(tags.Tags) != 1 {
		t.Errorf("service tags = %+v", tags.Tags)
	}
	missing := "arn:aws:servicediscovery:us-east-1:000000000000:service/srv-nope"
	if _, err := f.cm.ListTagsForResource(f.ctx, &sdk.ListTagsForResourceInput{ResourceARN: &missing}); code(err) != "ResourceNotFoundException" {
		t.Errorf("tags of a missing service: %v", err)
	}

	// Operations: three namespaces were created.
	ops := must[*sdk.ListOperationsOutput](t)(f.cm.ListOperations(f.ctx, &sdk.ListOperationsInput{Filters: []types.OperationFilter{{Name: types.OperationFilterNameType, Values: []string{"CREATE_NAMESPACE"}}}}))
	if len(ops.Operations) != 3 {
		t.Errorf("create-namespace operations = %d", len(ops.Operations))
	}
	byNamespace := must[*sdk.ListOperationsOutput](t)(f.cm.ListOperations(f.ctx, &sdk.ListOperationsInput{Filters: []types.OperationFilter{{Name: types.OperationFilterNameNamespaceId, Values: []string{a}}}}))
	if len(byNamespace.Operations) != 1 {
		t.Errorf("operations on alpha = %d", len(byNamespace.Operations))
	}

	// Updates.
	update := must[*sdk.UpdateHttpNamespaceOutput](t)(f.cm.UpdateHttpNamespace(f.ctx, &sdk.UpdateHttpNamespaceInput{Id: &a, Namespace: &types.HttpNamespaceChange{Description: aws.String("first")}}))
	if op := must[*sdk.GetOperationOutput](t)(f.cm.GetOperation(f.ctx, &sdk.GetOperationInput{OperationId: update.OperationId})); op.Operation.Type != types.OperationTypeUpdateNamespace {
		t.Errorf("update operation = %+v", op.Operation)
	}
	if got := must[*sdk.GetNamespaceOutput](t)(f.cm.GetNamespace(f.ctx, &sdk.GetNamespaceInput{Id: &a})); aws.ToString(got.Namespace.Description) != "first" {
		t.Errorf("description = %q", aws.ToString(got.Namespace.Description))
	}
	svcID := aws.ToString(services.Services[0].Id)
	must[*sdk.UpdateServiceOutput](t)(f.cm.UpdateService(f.ctx, &sdk.UpdateServiceInput{Id: &svcID, Service: &types.ServiceChange{Description: aws.String("orders go here")}}))
	if got := must[*sdk.GetServiceOutput](t)(f.cm.GetService(f.ctx, &sdk.GetServiceInput{Id: &svcID})); aws.ToString(got.Service.Description) != "orders go here" {
		t.Errorf("service description = %q", aws.ToString(got.Service.Description))
	}
	must[*sdk.UpdateServiceAttributesOutput](t)(f.cm.UpdateServiceAttributes(f.ctx, &sdk.UpdateServiceAttributesInput{ServiceId: &svcID, Attributes: map[string]string{"k1": "v1", "k2": "v2"}}))
	must[*sdk.DeleteServiceAttributesOutput](t)(f.cm.DeleteServiceAttributes(f.ctx, &sdk.DeleteServiceAttributesInput{ServiceId: &svcID, Attributes: []string{"k1"}}))
	if got := must[*sdk.GetServiceAttributesOutput](t)(f.cm.GetServiceAttributes(f.ctx, &sdk.GetServiceAttributesInput{ServiceId: &svcID})); len(got.ServiceAttributes.Attributes) != 1 || got.ServiceAttributes.Attributes["k2"] != "v2" {
		t.Errorf("service attributes = %+v", got.ServiceAttributes)
	}
}

func TestPrivateDNSNamespaceKeepsRoute53Records(t *testing.T) {
	f := setup(t)
	op := must[*sdk.CreatePrivateDnsNamespaceOutput](t)(f.cm.CreatePrivateDnsNamespace(f.ctx, &sdk.CreatePrivateDnsNamespaceInput{Name: aws.String("corp.local"), Vpc: aws.String("vpc-123")}))
	ns := must[*sdk.GetOperationOutput](t)(f.cm.GetOperation(f.ctx, &sdk.GetOperationInput{OperationId: op.OperationId})).Operation.Targets["NAMESPACE"]
	got := must[*sdk.GetNamespaceOutput](t)(f.cm.GetNamespace(f.ctx, &sdk.GetNamespaceInput{Id: &ns}))
	zone := aws.ToString(got.Namespace.Properties.DnsProperties.HostedZoneId)
	if zone == "" || aws.ToInt64(got.Namespace.Properties.DnsProperties.SOA.TTL) != 15 {
		t.Fatalf("DNS properties = %+v", got.Namespace.Properties.DnsProperties)
	}
	hosted := must[*route53.GetHostedZoneOutput](t)(f.r53.GetHostedZone(f.ctx, &route53.GetHostedZoneInput{Id: &zone}))
	if !hosted.HostedZone.Config.PrivateZone || aws.ToString(hosted.HostedZone.Name) != "corp.local." || len(hosted.VPCs) != 1 || aws.ToString(hosted.VPCs[0].VPCId) != "vpc-123" {
		t.Fatalf("hosted zone = %+v %+v", hosted.HostedZone, hosted.VPCs)
	}

	svc := must[*sdk.CreateServiceOutput](t)(f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String("api"), NamespaceId: &ns,
		DnsConfig: &types.DnsConfig{RoutingPolicy: types.RoutingPolicyMultivalue, DnsRecords: []types.DnsRecord{{Type: types.RecordTypeA, TTL: aws.Int64(60)}, {Type: types.RecordTypeSrv, TTL: aws.Int64(60)}}}}))
	if svc.Service.Type != types.ServiceTypeDnsHttp {
		t.Errorf("service type = %s", svc.Service.Type)
	}
	id := aws.ToString(svc.Service.Id)
	if _, err := f.cm.RegisterInstance(f.ctx, &sdk.RegisterInstanceInput{ServiceId: &id, InstanceId: aws.String("a"), Attributes: map[string]string{"AWS_INSTANCE_IPV4": "10.0.0.7"}}); code(err) != "InvalidInput" {
		t.Errorf("an instance without the port the SRV record needs: %v", err)
	}
	f.register(t, id, "a", map[string]string{"AWS_INSTANCE_IPV4": "10.0.0.7", "AWS_INSTANCE_PORT": "8080"})
	f.register(t, id, "b", map[string]string{"AWS_INSTANCE_IPV4": "10.0.0.8", "AWS_INSTANCE_PORT": "8080"})

	records := func() map[string][]string {
		out := map[string][]string{}
		page := must[*route53.ListResourceRecordSetsOutput](t)(f.r53.ListResourceRecordSets(f.ctx, &route53.ListResourceRecordSetsInput{HostedZoneId: &zone}))
		for _, r := range page.ResourceRecordSets {
			if r.Type == r53types.RRTypeNs || r.Type == r53types.RRTypeSoa {
				continue
			}
			for _, v := range r.ResourceRecords {
				out[aws.ToString(r.Name)+" "+string(r.Type)+" "+aws.ToString(r.SetIdentifier)] = append(out[aws.ToString(r.Name)+" "+string(r.Type)+" "+aws.ToString(r.SetIdentifier)], aws.ToString(v.Value))
			}
		}
		return out
	}
	want := map[string][]string{
		"api.corp.local. A a":   {"10.0.0.7"},
		"api.corp.local. A b":   {"10.0.0.8"},
		"api.corp.local. SRV a": {"1 1 8080 a.api.corp.local"},
		"api.corp.local. SRV b": {"1 1 8080 b.api.corp.local"},
		"a.api.corp.local. A ":  {"10.0.0.7"},
		"b.api.corp.local. A ":  {"10.0.0.8"},
	}
	if got := records(); !mapsEqual(got, want) {
		t.Fatalf("records after registering = %v", got)
	}

	// Registering again with a new address replaces the record; deregistering removes them.
	f.register(t, id, "a", map[string]string{"AWS_INSTANCE_IPV4": "10.0.0.9", "AWS_INSTANCE_PORT": "9090"})
	if got := records(); got["api.corp.local. A a"][0] != "10.0.0.9" || got["api.corp.local. SRV a"][0] != "1 1 9090 a.api.corp.local" {
		t.Errorf("records after changing an instance = %v", got)
	}
	must[*sdk.DeregisterInstanceOutput](t)(f.cm.DeregisterInstance(f.ctx, &sdk.DeregisterInstanceInput{ServiceId: &id, InstanceId: aws.String("a")}))
	if got := records(); len(got) != 3 || got["api.corp.local. A b"] == nil {
		t.Errorf("records after deregistering a = %v", got)
	}
	// Changing the service's records rewrites the instance's.
	must[*sdk.UpdateServiceOutput](t)(f.cm.UpdateService(f.ctx, &sdk.UpdateServiceInput{Id: &id, Service: &types.ServiceChange{DnsConfig: &types.DnsConfigChange{DnsRecords: []types.DnsRecord{{Type: types.RecordTypeA, TTL: aws.Int64(30)}}}}}))
	if got := records(); !mapsEqual(got, map[string][]string{"api.corp.local. A b": {"10.0.0.8"}}) {
		t.Errorf("records after dropping SRV = %v", got)
	}

	must[*sdk.DeregisterInstanceOutput](t)(f.cm.DeregisterInstance(f.ctx, &sdk.DeregisterInstanceInput{ServiceId: &id, InstanceId: aws.String("b")}))
	must[*sdk.DeleteServiceOutput](t)(f.cm.DeleteService(f.ctx, &sdk.DeleteServiceInput{Id: &id}))
	must[*sdk.DeleteNamespaceOutput](t)(f.cm.DeleteNamespace(f.ctx, &sdk.DeleteNamespaceInput{Id: &ns}))
	if _, err := f.r53.GetHostedZone(f.ctx, &route53.GetHostedZoneInput{Id: &zone}); err == nil {
		t.Error("the namespace's hosted zone is still there")
	}
}

func mapsEqual(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

func TestPublicDNSNamespaceAndValidation(t *testing.T) {
	f := setup(t)
	if _, err := f.cm.CreatePublicDnsNamespace(f.ctx, &sdk.CreatePublicDnsNamespaceInput{Name: aws.String("nodots")}); code(err) != "InvalidInput" {
		t.Errorf("a public namespace name that isn't a domain: %v", err)
	}
	if _, err := f.cm.CreateHttpNamespace(f.ctx, &sdk.CreateHttpNamespaceInput{Name: aws.String("arn:aws:x")}); code(err) != "InvalidInput" {
		t.Errorf("a namespace name that is an ARN: %v", err)
	}
	op := must[*sdk.CreatePublicDnsNamespaceOutput](t)(f.cm.CreatePublicDnsNamespace(f.ctx, &sdk.CreatePublicDnsNamespaceInput{Name: aws.String("example.com")}))
	ns := must[*sdk.GetOperationOutput](t)(f.cm.GetOperation(f.ctx, &sdk.GetOperationInput{OperationId: op.OperationId})).Operation.Targets["NAMESPACE"]
	got := must[*sdk.GetNamespaceOutput](t)(f.cm.GetNamespace(f.ctx, &sdk.GetNamespaceInput{Id: &ns}))
	zone := aws.ToString(got.Namespace.Properties.DnsProperties.HostedZoneId)
	if hosted := must[*route53.GetHostedZoneOutput](t)(f.r53.GetHostedZone(f.ctx, &route53.GetHostedZoneInput{Id: &zone})); hosted.HostedZone.Config.PrivateZone {
		t.Error("a public namespace made a private zone")
	}
	// A public DNS namespace takes a Route 53 health check config; a private one doesn't.
	must[*sdk.CreateServiceOutput](t)(f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String("web"), NamespaceId: &ns,
		DnsConfig:         &types.DnsConfig{DnsRecords: []types.DnsRecord{{Type: types.RecordTypeA, TTL: aws.Int64(10)}}},
		HealthCheckConfig: &types.HealthCheckConfig{Type: types.HealthCheckTypeHttp, ResourcePath: aws.String("/health")}}))
	if _, err := f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String("both"), NamespaceId: &ns,
		DnsConfig:               &types.DnsConfig{DnsRecords: []types.DnsRecord{{Type: types.RecordTypeA, TTL: aws.Int64(10)}}},
		HealthCheckConfig:       &types.HealthCheckConfig{Type: types.HealthCheckTypeHttp},
		HealthCheckCustomConfig: &types.HealthCheckCustomConfig{}}); code(err) != "InvalidInput" {
		t.Errorf("both kinds of health check: %v", err)
	}
	private := must[*sdk.CreatePrivateDnsNamespaceOutput](t)(f.cm.CreatePrivateDnsNamespace(f.ctx, &sdk.CreatePrivateDnsNamespaceInput{Name: aws.String("corp.local"), Vpc: aws.String("vpc-1")}))
	pns := must[*sdk.GetOperationOutput](t)(f.cm.GetOperation(f.ctx, &sdk.GetOperationInput{OperationId: private.OperationId})).Operation.Targets["NAMESPACE"]
	if _, err := f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String("web"), NamespaceId: &pns,
		DnsConfig:         &types.DnsConfig{DnsRecords: []types.DnsRecord{{Type: types.RecordTypeA, TTL: aws.Int64(10)}}},
		HealthCheckConfig: &types.HealthCheckConfig{Type: types.HealthCheckTypeHttp}}); code(err) != "InvalidInput" {
		t.Errorf("a Route 53 health check in a private namespace: %v", err)
	}
	// A service of type HTTP in a DNS namespace has no DNS records.
	httpOnly := must[*sdk.CreateServiceOutput](t)(f.cm.CreateService(f.ctx, &sdk.CreateServiceInput{Name: aws.String("httponly"), NamespaceId: &pns, Type: types.ServiceTypeOptionHttp}))
	if httpOnly.Service.Type != types.ServiceTypeHttp || httpOnly.Service.DnsConfig != nil {
		t.Errorf("HTTP service in a DNS namespace = %+v", httpOnly.Service)
	}
}
