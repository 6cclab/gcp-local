package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	usageapi "cloud.google.com/go/serviceusage/apiv1"
	"cloud.google.com/go/serviceusage/apiv1/serviceusagepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/gcp/compute"
	"github.com/6cclab/stackyard/pkg/gcp/gateway"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
	"github.com/6cclab/stackyard/pkg/gcp/serviceusage"
)

func TestServiceUsageGatewayAndEnforcement(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	const project = "usage-project"
	parent := "projects/" + project
	usage := serviceusage.Open(dir)
	t.Cleanup(func() { usage.Close() })
	usageHandler, err := usage.Handler()
	if err != nil {
		t.Fatal(err)
	}
	gw := gateway.New(dir)
	t.Cleanup(func() { gw.Close() })
	gw.Mount("service_usage", usageHandler)
	edge := httptest.NewServer(gw)
	t.Cleanup(edge.Close)
	usageClient, err := usageapi.NewRESTClient(ctx, option.WithEndpoint(edge.URL+"/service_usage"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { usageClient.Close() })
	serviceName := func(name string) string {
		return parent + "/services/" + name + ".googleapis.com"
	}
	enable := func(name string) {
		t.Helper()
		op, err := usageClient.EnableService(ctx, &serviceusagepb.EnableServiceRequest{Name: serviceName(name)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	enable("cloudfunctions")
	_, err = usageClient.DisableService(ctx, &serviceusagepb.DisableServiceRequest{Name: serviceName("artifactregistry")})
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) || apiErr.Code != 400 {
		t.Fatalf("disable with dependents = %v", err)
	}
	op, err := usageClient.DisableService(ctx, &serviceusagepb.DisableServiceRequest{Name: serviceName("artifactregistry"), DisableDependentServices: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	for _, service := range []string{"artifactregistry", "run", "cloudfunctions"} {
		got, err := usageClient.GetService(ctx, &serviceusagepb.GetServiceRequest{Name: serviceName(service)})
		if err != nil || got.GetState() != serviceusagepb.State_DISABLED {
			t.Fatalf("%s after cascade = %v, %v", service, got, err)
		}
	}

	guard := iamcheck.New(iamcheck.Options{StateDir: dir, ServiceEnabled: usage.Enabled, SkipIAM: true})
	t.Cleanup(func() { guard.Close() })
	computeService, err := compute.Open(dir, compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { computeService.Close() })
	computeHandler, err := computeService.Handler()
	if err != nil {
		t.Fatal(err)
	}
	computeEdge := httptest.NewServer(guard.Wrap(computeHandler))
	t.Cleanup(computeEdge.Close)
	computeClient, err := computeapi.NewNetworksRESTClient(ctx, option.WithEndpoint(computeEdge.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { computeClient.Close() })
	_, err = computeClient.List(ctx, &computepb.ListNetworksRequest{Project: project}).Next()
	if !errors.As(err, &apiErr) || apiErr.Code != 403 || !strings.Contains(apiErr.Body, "SERVICE_DISABLED") ||
		!strings.Contains(apiErr.Body, "projects/"+gcplocal.ProjectNumber(project)) {
		t.Fatalf("REST disabled error = %v", err)
	}
	enable("compute")
	if _, err := computeClient.List(ctx, &computepb.ListNetworksRequest{Project: project}).Next(); !errors.Is(err, iterator.Done) {
		t.Fatalf("enabled Compute list = %v", err)
	}

	ps, err := pubsub.Open(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	psHandler, err := ps.Handler()
	if err != nil {
		t.Fatal(err)
	}
	psEdge := httptest.NewUnstartedServer(guard.Wrap(psHandler))
	psEdge.EnableHTTP2 = true
	psEdge.StartTLS()
	t.Cleanup(psEdge.Close)
	transport := psEdge.Client().Transport.(*http.Transport)
	conn, err := grpc.NewClient(psEdge.Listener.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(transport.TLSClientConfig)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	publisher := pubsubpb.NewPublisherClient(conn)
	_, err = publisher.ListTopics(ctx, &pubsubpb.ListTopicsRequest{Project: parent})
	st := status.Convert(err)
	if st.Code() != codes.PermissionDenied {
		t.Fatalf("gRPC disabled error = %v", err)
	}
	if details := st.Details(); len(details) != 1 {
		t.Fatalf("gRPC disabled details = %v", details)
	} else if info, ok := details[0].(*errdetails.ErrorInfo); !ok || info.GetReason() != "SERVICE_DISABLED" || info.GetMetadata()["service"] != "pubsub.googleapis.com" {
		t.Fatalf("gRPC disabled details = %v", details)
	}
	enable("pubsub")
	if _, err := publisher.ListTopics(ctx, &pubsubpb.ListTopicsRequest{Project: parent}); err != nil {
		t.Fatalf("enabled Pub/Sub list = %v", err)
	}
}

func TestServiceUsageQuotaOverride(t *testing.T) {
	s := serviceusage.Open(t.TempDir())
	t.Cleanup(func() { s.Close() })
	h, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	base := "/v1beta1/projects/quota-project/services/compute.googleapis.com/consumerQuotaMetrics/compute.googleapis.com%2Fn2_cpus/limits/%2Fproject%2Fregion"
	call := func(method, path, body string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		if rec.Code != 200 {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		var data map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	op := call(http.MethodPost, base+"/consumerOverrides", `{"overrideValue":"8","dimensions":{"region":"us-central1"}}`)
	name := op["response"].(map[string]any)["name"].(string)
	_, id, _ := strings.Cut(name, "/consumerOverrides/")
	limit := call(http.MethodGet, base, "")
	bucket := limit["quotaBuckets"].([]any)[0].(map[string]any)
	if bucket["effectiveLimit"] != "8" || limit["unit"] != "/project/region" {
		t.Fatalf("limit = %v", limit)
	}
	call(http.MethodPatch, base+"/consumerOverrides/"+id, `{"overrideValue":"5"}`)
	got := call(http.MethodGet, base+"/consumerOverrides/"+id, "")
	if got["overrideValue"] != "5" || got["dimensions"].(map[string]any)["region"] != "us-central1" {
		t.Fatalf("updated override = %v", got)
	}
	call(http.MethodDelete, base+"/consumerOverrides/"+id, "")
}
