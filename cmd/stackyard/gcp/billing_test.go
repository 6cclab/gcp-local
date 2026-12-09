package gcp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	billingapi "cloud.google.com/go/billing/apiv1"
	billingpb "cloud.google.com/go/billing/apiv1/billingpb"
	budgets "cloud.google.com/go/billing/budgets/apiv1"
	pb "cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/api/option"
	psapi "google.golang.org/api/pubsub/v1"
	"google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/6cclab/stackyard/pkg/gcp/billing"
	"github.com/6cclab/stackyard/pkg/gcp/billing/meter"
	"github.com/6cclab/stackyard/pkg/gcp/compute"
	"github.com/6cclab/stackyard/pkg/gcp/gateway"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
)

type billingTestClock struct {
	nanos atomic.Int64
}

func newBillingTestClock(now time.Time) *billingTestClock {
	c := new(billingTestClock)
	c.nanos.Store(now.UnixNano())
	return c
}

func (c *billingTestClock) now() time.Time       { return time.Unix(0, c.nanos.Load()).UTC() }
func (c *billingTestClock) step(d time.Duration) { c.nanos.Add(d.Nanoseconds()) }

func billingTestServer(t *testing.T, root string, opts billing.Options) (*billing.Service, *httptest.Server) {
	t.Helper()
	bill, err := billing.OpenWithOptions(root, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bill.Close() })
	h, err := bill.Handler()
	if err != nil {
		t.Fatal(err)
	}
	gw := gateway.New(root)
	t.Cleanup(func() { gw.Close() })
	gw.MountBilling(h, bill.UnlinkProject)
	gw.Mount("_gcp-local", bill.LocalHandler())
	srv := httptest.NewServer(billingGateway(gw, gw))
	t.Cleanup(srv.Close)
	return bill, srv
}

func injectBillingCost(t *testing.T, srv *httptest.Server, project string, cost float64) {
	t.Helper()
	body := fmt.Sprintf(`{"project":%q,"service":%q,"sku":%q,"cost":%g}`, project, meter.ComputeService, meter.ComputeCPU, cost)
	resp, err := srv.Client().Post(srv.URL+"/_gcp-local/billing/usage", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("inject cost: %s", resp.Status)
	}
}

func TestBillingBudgetDelivery(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	clock := newBillingTestClock(time.Date(2026, 5, 15, 12, 0, 0, 0, time.UTC))
	ps, err := pubsub.Open(root, clock.now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	h, err := ps.Handler()
	if err != nil {
		t.Fatal(err)
	}
	psSrv := httptest.NewServer(h)
	t.Cleanup(psSrv.Close)
	pc, err := psapi.NewService(ctx, option.WithEndpoint(psSrv.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	guard := iamcheck.New(iamcheck.Options{StateDir: root, Now: clock.now})
	t.Cleanup(func() { guard.Close() })
	bill, srv := billingTestServer(t, root, billing.Options{
		Now: clock.now, Publish: billingPublisher(ps, &enforcement{on: true, guard: guard}),
	})
	const topic = "projects/my-project/topics/budget"
	const sub = "projects/my-project/subscriptions/budget"
	if _, err := pc.Projects.Topics.Create(topic, &psapi.Topic{}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := pc.Projects.Subscriptions.Create(sub, &psapi.Subscription{Topic: topic}).Do(); err != nil {
		t.Fatal(err)
	}
	client, err := budgets.NewBudgetRESTClient(ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	b, err := client.CreateBudget(ctx, &pb.CreateBudgetRequest{Parent: billing.DefaultAccount, Budget: &pb.Budget{
		DisplayName:       "May budget",
		Amount:            &pb.BudgetAmount{BudgetAmount: &pb.BudgetAmount_SpecifiedAmount{SpecifiedAmount: &money.Money{Units: 100}}},
		BudgetFilter:      &pb.Filter{Projects: []string{"projects/" + gcplocal.ProjectNumber("my-project")}},
		ThresholdRules:    []*pb.ThresholdRule{{ThresholdPercent: .5}, {ThresholdPercent: .9}},
		NotificationsRule: &pb.NotificationsRule{PubsubTopic: topic, SchemaVersion: "1.0"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, budID, _ := strings.Cut(b.GetName(), "/budgets/")
	pull := func() []*psapi.ReceivedMessage {
		t.Helper()
		out, err := pc.Projects.Subscriptions.Pull(sub, &psapi.PullRequest{ReturnImmediately: true, MaxMessages: 10}).Do()
		if err != nil {
			t.Fatal(err)
		}
		return out.ReceivedMessages
	}
	check := func(cost, threshold float64) {
		t.Helper()
		got := pull()
		if len(got) != 1 {
			t.Fatalf("pull got %d messages, want 1", len(got))
		}
		msg := got[0].Message
		if attrs := msg.Attributes; len(attrs) != 3 || attrs["billingAccountId"] != "000000-000000-000000" ||
			attrs["budgetId"] != budID || attrs["schemaVersion"] != "1.0" {
			t.Fatalf("attributes = %v", attrs)
		}
		// The v1 REST Pub/Sub representation base64-encodes message data.
		data, err := base64.StdEncoding.DecodeString(msg.Data)
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["budgetDisplayName"] != "May budget" || payload["costAmount"] != cost ||
			payload["budgetAmount"] != float64(100) || payload["costIntervalStart"] != "2026-05-01T07:00:00Z" ||
			payload["budgetAmountType"] != "SPECIFIED_AMOUNT" || payload["currencyCode"] != "USD" {
			t.Fatalf("notification = %s", data)
		}
		if threshold == 0 {
			if _, ok := payload["alertThresholdExceeded"]; ok {
				t.Fatalf("unexpected threshold: %s", data)
			}
		} else if payload["alertThresholdExceeded"] != threshold {
			t.Fatalf("want threshold %g: %s", threshold, data)
		}
		if _, err := pc.Projects.Subscriptions.Acknowledge(sub, &psapi.AcknowledgeRequest{AckIds: []string{got[0].AckId}}).Do(); err != nil {
			t.Fatal(err)
		}
	}
	tick := func() {
		t.Helper()
		if err := bill.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	injectBillingCost(t, srv, "other-project", 110)
	tick()
	if got := pull(); len(got) != 0 {
		t.Fatalf("published before first update: %v", got)
	}
	clock.step(billing.NotificationInterval)
	if err := bill.Tick(ctx); status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "PermissionDenied") {
		t.Fatalf("expected publisher IAM denial, got %v", err)
	}
	if got := pull(); len(got) != 0 {
		t.Fatalf("published without permission: %v", got)
	}
	if _, err := ps.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: topic, Policy: &iampb.Policy{Bindings: []*iampb.Binding{{
		Role: "roles/pubsub.publisher", Members: []string{billing.PublisherMember},
	}}}}); err != nil {
		t.Fatal(err)
	}
	tick()
	check(0, 0)
	injectBillingCost(t, srv, "my-project", 51)
	tick()
	if got := pull(); len(got) != 0 {
		t.Fatalf("published twice in one slot: %v", got)
	}
	clock.step(billing.NotificationInterval)
	tick()
	check(51, .5)
	injectBillingCost(t, srv, "my-project", 40)
	clock.step(billing.NotificationInterval)
	tick()
	check(91, .9)
}

func TestBillingComputeUsage(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	clock := newBillingTestClock(time.Date(2026, 5, 15, 12, 0, 0, 0, time.UTC))
	vm, err := compute.Open(root, compute.Options{Now: clock.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vm.Close() })
	h, err := vm.Handler()
	if err != nil {
		t.Fatal(err)
	}
	cs := httptest.NewServer(h)
	t.Cleanup(cs.Close)
	instances, err := computeapi.NewInstancesRESTClient(ctx, option.WithEndpoint(cs.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { instances.Close() })
	bill, srv := billingTestServer(t, root, billing.Options{Now: clock.now, Sources: []billing.UsageSource{vm}})
	client, err := billingapi.NewCloudBillingRESTClient(ctx, option.WithEndpoint(srv.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	const project = "my-project"
	const zone = "us-central1-a"
	if _, err := client.UpdateProjectBillingInfo(ctx, &billingpb.UpdateProjectBillingInfoRequest{Name: "projects/" + project,
		ProjectBillingInfo: &billingpb.ProjectBillingInfo{BillingAccountName: billing.DefaultAccount},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := instances.Insert(ctx, &computepb.InsertInstanceRequest{Project: project, Zone: zone, InstanceResource: &computepb.Instance{
		Name: proto.String("billed-vm"), MachineType: proto.String("e2-standard-2"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), InitializeParams: &computepb.AttachedDiskInitializeParams{
			SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12"),
		}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{}},
	}}); err != nil {
		t.Fatal(err)
	}
	clock.step(time.Second)
	if err := vm.Tick(); err != nil {
		t.Fatal(err)
	}
	got, err := instances.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: "billed-vm"})
	if err != nil || got.GetStatus() != "RUNNING" {
		t.Fatalf("VM = %v, %v", got, err)
	}
	clock.step(time.Hour)
	for range 2 {
		if err := bill.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	resp, err := srv.Client().Get(srv.URL + "/_gcp-local/billing/spend")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var rows []struct {
		Project, Service string
		Cost             float64
	}
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	want := 2*.031611 + 8*.004237
	if len(rows) != 1 || rows[0].Project != project || rows[0].Service != meter.ComputeService || math.Abs(rows[0].Cost-want) > 1e-9 {
		t.Fatalf("spend = %v, want %g", rows, want)
	}
}
