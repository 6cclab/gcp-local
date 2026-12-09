package stack_test

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	apigwtypes "github.com/aws/aws-sdk-go-v2/service/apigateway/types"
	gw "github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	gwtypes "github.com/aws/aws-sdk-go-v2/service/apigatewayv2/types"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	sd "github.com/aws/aws-sdk-go-v2/service/servicediscovery"
	sdtypes "github.com/aws/aws-sdk-go-v2/service/servicediscovery/types"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
)

// backend answers with the Host header and path it was called with, and the
// name it was given.
func vpcBackend(t *testing.T, name string) (host string, port int) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s host=%s path=%s", name, r.Host, r.URL.Path)
	}))
	t.Cleanup(server.Close)
	host, text, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	return host, mustOK[int](t)(strconv.Atoi(text))
}

func get(t *testing.T, url, host string) (int, string) {
	t.Helper()
	req := mustOK[*http.Request](t)(http.NewRequestWithContext(t.Context(), "GET", url, nil))
	if host != "" {
		req.Host = host
	}
	res := mustOK[*http.Response](t)(http.DefaultClient.Do(req))
	defer res.Body.Close()
	return res.StatusCode, string(mustOK[[]byte](t)(io.ReadAll(res.Body)))
}

// makeLoadBalancer makes a load balancer with a listener on the given port
// that forwards to a backend registered as an IP target, and returns the load
// balancer's and the listener's ARNs.
func makeLoadBalancer(t *testing.T, edge *awstest.Stack, kind elbtypes.LoadBalancerTypeEnum, protocol string, listenerPort int32, backendHost string, backendPort int) (lb, listener string) {
	t.Helper()
	c := elb.NewFromConfig(edge.Config())
	ctx := t.Context()
	balancer := mustOK[*elb.CreateLoadBalancerOutput](t)(c.CreateLoadBalancer(ctx, &elb.CreateLoadBalancerInput{Name: aws.String("private-" + string(kind)), Type: kind})).LoadBalancers[0]
	group := mustOK[*elb.CreateTargetGroupOutput](t)(c.CreateTargetGroup(ctx, &elb.CreateTargetGroupInput{Name: aws.String("backend-" + string(kind)), TargetType: "ip",
		Protocol: elbtypes.ProtocolEnum(protocol), Port: aws.Int32(int32(backendPort))})).TargetGroups[0]
	mustOK[*elb.RegisterTargetsOutput](t)(c.RegisterTargets(ctx, &elb.RegisterTargetsInput{TargetGroupArn: group.TargetGroupArn, Targets: []elbtypes.TargetDescription{{Id: aws.String(backendHost)}}}))
	l := mustOK[*elb.CreateListenerOutput](t)(c.CreateListener(ctx, &elb.CreateListenerInput{LoadBalancerArn: balancer.LoadBalancerArn, Protocol: elbtypes.ProtocolEnum(protocol), Port: aws.Int32(listenerPort),
		DefaultActions: []elbtypes.Action{{Type: "forward", TargetGroupArn: group.TargetGroupArn}}})).Listeners[0]
	return aws.ToString(balancer.LoadBalancerArn), aws.ToString(l.ListenerArn)
}

// A REST API integration through a VPC link goes to the listener of the link's
// network load balancer that takes the URI's port, with the URI's host as its
// Host header.
func TestRESTVPCLinkReachesTheNetworkLoadBalancer(t *testing.T) {
	st, edge, clock := open(t)
	st.SetEndpoint(edge.URL)
	ctx := t.Context()
	host, port := vpcBackend(t, "orders")
	nlb, _ := makeLoadBalancer(t, edge, "network", "TCP", 8080, host, port)
	clock.Advance(time.Second)
	st.Tick(ctx)

	c := apigw.NewFromConfig(edge.Config())
	link := mustOK[*apigw.CreateVpcLinkOutput](t)(c.CreateVpcLink(ctx, &apigw.CreateVpcLinkInput{Name: aws.String("to-nlb"), TargetArns: []string{nlb}}))
	api := mustOK[*apigw.CreateRestApiOutput](t)(c.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("private-rest")}))
	integrate := func(part, uri string) {
		res := mustOK[*apigw.CreateResourceOutput](t)(c.CreateResource(ctx, &apigw.CreateResourceInput{RestApiId: api.Id, ParentId: api.RootResourceId, PathPart: aws.String(part)}))
		mustOK[*apigw.PutMethodOutput](t)(c.PutMethod(ctx, &apigw.PutMethodInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: aws.String("GET"), AuthorizationType: aws.String("NONE")}))
		mustOK[*apigw.PutIntegrationOutput](t)(c.PutIntegration(ctx, &apigw.PutIntegrationInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: aws.String("GET"), Type: apigwtypes.IntegrationTypeHttpProxy,
			IntegrationHttpMethod: aws.String("GET"), Uri: aws.String(uri), ConnectionType: apigwtypes.ConnectionTypeVpcLink, ConnectionId: link.Id}))
	}
	integrate("data", "http://orders.internal.example:8080/data")
	integrate("other-port", "http://orders.internal.example:9090/other-port")
	mustOK[*apigw.CreateDeploymentOutput](t)(c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: api.Id, StageName: aws.String("prod")}))
	base := edge.URL + "/_aws-local/execute-api/" + aws.ToString(api.Id) + "/prod"

	if status, body := get(t, base+"/data", ""); status != 200 || body != "orders host=orders.internal.example:8080 path=/data" {
		t.Errorf("through the load balancer = %d %q", status, body)
	}
	// No listener of the load balancer takes port 9090.
	if status, body := get(t, base+"/other-port", ""); status != 500 || !strings.Contains(body, "Internal server error") {
		t.Errorf("a port with no listener = %d %q", status, body)
	}
}

// An HTTP API integration whose URI is a listener ARN goes to that listener.
func TestHTTPAPIVPCLinkReachesTheListener(t *testing.T) {
	st, edge, clock := open(t)
	st.SetEndpoint(edge.URL)
	ctx := t.Context()
	host, port := vpcBackend(t, "web")
	_, listener := makeLoadBalancer(t, edge, "application", "HTTP", 80, host, port)
	clock.Advance(time.Second)
	st.Tick(ctx)

	c := gw.NewFromConfig(edge.Config())
	link := mustOK[*gw.CreateVpcLinkOutput](t)(c.CreateVpcLink(ctx, &gw.CreateVpcLinkInput{Name: aws.String("to-alb"), SubnetIds: []string{"subnet-1"}}))
	api := mustOK[*gw.CreateApiOutput](t)(c.CreateApi(ctx, &gw.CreateApiInput{Name: aws.String("private-http"), ProtocolType: gwtypes.ProtocolTypeHttp}))
	integrate := func(uri string) string {
		return aws.ToString(mustOK[*gw.CreateIntegrationOutput](t)(c.CreateIntegration(ctx, &gw.CreateIntegrationInput{ApiId: api.ApiId, IntegrationType: gwtypes.IntegrationTypeHttpProxy,
			IntegrationMethod: aws.String("ANY"), IntegrationUri: aws.String(uri), ConnectionType: gwtypes.ConnectionTypeVpcLink, ConnectionId: link.VpcLinkId, PayloadFormatVersion: aws.String("1.0")})).IntegrationId)
	}
	for key, uri := range map[string]string{
		"GET /web":     listener,
		"GET /missing": listener[:strings.LastIndex(listener, "/")] + "/0000000000000000",
	} {
		mustOK[*gw.CreateRouteOutput](t)(c.CreateRoute(ctx, &gw.CreateRouteInput{ApiId: api.ApiId, RouteKey: aws.String(key), Target: aws.String("integrations/" + integrate(uri))}))
	}
	mustOK[*gw.CreateStageOutput](t)(c.CreateStage(ctx, &gw.CreateStageInput{ApiId: api.ApiId, StageName: aws.String("$default"), AutoDeploy: aws.Bool(true)}))
	base := edge.URL + "/_aws-local/execute-api/" + aws.ToString(api.ApiId)

	if status, body := get(t, base+"/web", ""); status != 200 || body != "web host=127.0.0.1 path=/" {
		t.Errorf("through the listener = %d %q", status, body)
	}
	if status, body := get(t, base+"/missing", ""); status != 500 {
		t.Errorf("a listener that doesn't exist = %d %q", status, body)
	}
}

// An HTTP API integration whose URI is a Cloud Map service goes to a healthy
// instance of the service.
func TestHTTPAPIVPCLinkReachesCloudMapInstances(t *testing.T) {
	_, edge, _ := open(t)
	ctx := t.Context()
	healthyHost, healthyPort := vpcBackend(t, "healthy")
	sickHost, sickPort := vpcBackend(t, "unhealthy")

	m := sd.NewFromConfig(edge.Config())
	op := mustOK[*sd.CreateHttpNamespaceOutput](t)(m.CreateHttpNamespace(ctx, &sd.CreateHttpNamespaceInput{Name: aws.String("shop")}))
	ns := mustOK[*sd.GetOperationOutput](t)(m.GetOperation(ctx, &sd.GetOperationInput{OperationId: op.OperationId})).Operation.Targets["NAMESPACE"]
	svc := mustOK[*sd.CreateServiceOutput](t)(m.CreateService(ctx, &sd.CreateServiceInput{Name: aws.String("orders"), NamespaceId: aws.String(ns), HealthCheckCustomConfig: &sdtypes.HealthCheckCustomConfig{}})).Service
	for id, backend := range map[string]struct {
		host string
		port int
		init string
	}{"good": {healthyHost, healthyPort, "HEALTHY"}, "sick": {sickHost, sickPort, "UNHEALTHY"}} {
		mustOK[*sd.RegisterInstanceOutput](t)(m.RegisterInstance(ctx, &sd.RegisterInstanceInput{ServiceId: svc.Id, InstanceId: aws.String(id), Attributes: map[string]string{
			"AWS_INSTANCE_IPV4": backend.host, "AWS_INSTANCE_PORT": strconv.Itoa(backend.port), "AWS_INIT_HEALTH_STATUS": backend.init}}))
	}

	c := gw.NewFromConfig(edge.Config())
	link := mustOK[*gw.CreateVpcLinkOutput](t)(c.CreateVpcLink(ctx, &gw.CreateVpcLinkInput{Name: aws.String("to-cloud-map"), SubnetIds: []string{"subnet-1"}}))
	api := mustOK[*gw.CreateApiOutput](t)(c.CreateApi(ctx, &gw.CreateApiInput{Name: aws.String("cloud-map"), ProtocolType: gwtypes.ProtocolTypeHttp}))
	integration := mustOK[*gw.CreateIntegrationOutput](t)(c.CreateIntegration(ctx, &gw.CreateIntegrationInput{ApiId: api.ApiId, IntegrationType: gwtypes.IntegrationTypeHttpProxy,
		IntegrationMethod: aws.String("ANY"), IntegrationUri: svc.Arn, ConnectionType: gwtypes.ConnectionTypeVpcLink, ConnectionId: link.VpcLinkId, PayloadFormatVersion: aws.String("1.0")}))
	mustOK[*gw.CreateRouteOutput](t)(c.CreateRoute(ctx, &gw.CreateRouteInput{ApiId: api.ApiId, RouteKey: aws.String("GET /orders"), Target: aws.String("integrations/" + aws.ToString(integration.IntegrationId))}))
	mustOK[*gw.CreateStageOutput](t)(c.CreateStage(ctx, &gw.CreateStageInput{ApiId: api.ApiId, StageName: aws.String("$default"), AutoDeploy: aws.Bool(true)}))
	url := edge.URL + "/_aws-local/execute-api/" + aws.ToString(api.ApiId) + "/orders"

	// Whatever the random choice, only the healthy instance answers.
	for range 8 {
		if status, body := get(t, url, ""); status != 200 || !strings.HasPrefix(body, "healthy ") {
			t.Fatalf("with one unhealthy instance = %d %q", status, body)
		}
	}
	// With no healthy instance left there is nothing to call.
	mustOK[*sd.UpdateInstanceCustomHealthStatusOutput](t)(m.UpdateInstanceCustomHealthStatus(ctx, &sd.UpdateInstanceCustomHealthStatusInput{ServiceId: svc.Id, InstanceId: aws.String("good"), Status: sdtypes.CustomHealthStatusUnhealthy}))
	if status, body := get(t, url, ""); status != 500 {
		t.Errorf("with no healthy instance = %d %q", status, body)
	}
}
