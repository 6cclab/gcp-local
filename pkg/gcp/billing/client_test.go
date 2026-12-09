package billing

import (
	"context"
	"errors"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"testing"

	billingapi "cloud.google.com/go/billing/apiv1"
	pb "cloud.google.com/go/billing/apiv1/billingpb"
	budgetsapi "cloud.google.com/go/billing/budgets/apiv1"
	budgetpb "cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	money "google.golang.org/genproto/googleapis/type/money"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/gateway"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

// localTransport runs the actual client's HTTP requests through the gateway.
type localTransport struct{ handler http.Handler }

func (h localTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme, r.URL.Host = "", ""
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, r)
	if r.Body != nil {
		r.Body.Close()
	}
	return rec.Result(), nil
}

func billingClientOptions(t *testing.T, prefix string) []option.ClientOption {
	t.Helper()
	state := t.TempDir()
	s, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.random = rand.New(rand.NewSource(42))
	handler, err := s.Handler()
	if err != nil {
		t.Fatal(err)
	}
	gw := gateway.New(state)
	t.Cleanup(func() { gw.Close() })
	gw.MountBilling(handler, s.UnlinkProject)
	return []option.ClientOption{
		option.WithEndpoint("http://gateway" + prefix),
		option.WithoutAuthentication(),
		option.WithHTTPClient(&http.Client{Transport: localTransport{gw}}),
	}
}

func TestCloudBillingREST(t *testing.T) {
	ctx := t.Context()
	client, err := billingapi.NewCloudBillingRESTClient(ctx, billingClientOptions(t, "")...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	const project = "projects/my-project"
	const account = "billingAccounts/ABCD00-123456-789ABC"
	defaultAccount, err := client.GetBillingAccount(ctx, &pb.GetBillingAccountRequest{Name: DefaultAccount})
	if err != nil || defaultAccount.GetDisplayName() != "gcp-local billing account" || !defaultAccount.GetOpen() {
		t.Fatalf("default account = %v, %v", defaultAccount, err)
	}
	initial, err := client.GetProjectBillingInfo(ctx, &pb.GetProjectBillingInfoRequest{Name: project})
	if err != nil || initial.GetBillingEnabled() || initial.GetName() != project+"/billingInfo" {
		t.Fatalf("unlinked project = %v, %v", initial, err)
	}
	_, err = client.GetBillingAccount(ctx, &pb.GetBillingAccountRequest{Name: account})
	requireHTTPError(t, err, http.StatusNotFound)
	_, err = client.UpdateProjectBillingInfo(ctx, &pb.UpdateProjectBillingInfoRequest{
		Name: project, ProjectBillingInfo: &pb.ProjectBillingInfo{BillingAccountName: "billingAccounts/invalid"},
	})
	requireHTTPError(t, err, http.StatusBadRequest)
	link, err := client.UpdateProjectBillingInfo(ctx, &pb.UpdateProjectBillingInfoRequest{
		Name: project, ProjectBillingInfo: &pb.ProjectBillingInfo{BillingAccountName: account},
	})
	if err != nil || !link.GetBillingEnabled() || link.GetBillingAccountName() != account {
		t.Fatalf("linked project = %v, %v", link, err)
	}
	created, err := client.GetBillingAccount(ctx, &pb.GetBillingAccountRequest{Name: account})
	if err != nil || created.GetDisplayName() != "Billing account ABCD00-123456-789ABC" || !created.GetOpen() {
		t.Fatalf("created account = %v, %v", created, err)
	}
	byNumber, err := client.GetProjectBillingInfo(ctx, &pb.GetProjectBillingInfoRequest{Name: "projects/" + gcplocal.ProjectNumber("my-project")})
	if err != nil || !proto.Equal(link, byNumber) {
		t.Fatalf("read by project number = %v, %v", byNumber, err)
	}
	projects := client.ListProjectBillingInfo(ctx, &pb.ListProjectBillingInfoRequest{Name: account})
	if listed, err := projects.Next(); err != nil || !proto.Equal(listed, link) {
		t.Fatalf("linked projects = %v, %v", listed, err)
	}
	checkIAM(t, ctx, client, account)
	child, err := client.CreateBillingAccount(ctx, &pb.CreateBillingAccountRequest{
		Parent: account, BillingAccount: &pb.BillingAccount{DisplayName: "Team"},
	})
	if err != nil || child.GetMasterBillingAccount() != account || !accountName.MatchString(child.GetName()) {
		t.Fatalf("create subaccount = %v, %v", child, err)
	}
	accounts := client.ListBillingAccounts(ctx, &pb.ListBillingAccountsRequest{Filter: "master_billing_account=" + account})
	if listed, err := accounts.Next(); err != nil || !proto.Equal(listed, child) {
		t.Fatalf("list subaccounts = %v, %v", listed, err)
	}
	if _, err := accounts.Next(); !errors.Is(err, iterator.Done) {
		t.Fatalf("list subaccounts end = %v", err)
	}
	renamed, err := client.UpdateBillingAccount(ctx, &pb.UpdateBillingAccountRequest{
		Name: child.GetName(), Account: &pb.BillingAccount{DisplayName: "Team 2"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}},
	})
	if err != nil || renamed.GetDisplayName() != "Team 2" || renamed.GetMasterBillingAccount() != account {
		t.Fatalf("rename subaccount = %v, %v", renamed, err)
	}
	moved, err := client.MoveBillingAccount(ctx, &pb.MoveBillingAccountRequest{Name: account, DestinationParent: "organizations/123"})
	if err != nil || moved.GetParent() != "organizations/123" {
		t.Fatalf("move account = %v, %v", moved, err)
	}
	off, err := client.UpdateProjectBillingInfo(ctx, &pb.UpdateProjectBillingInfoRequest{Name: project, ProjectBillingInfo: &pb.ProjectBillingInfo{}})
	if err != nil || !proto.Equal(off, initial) {
		t.Fatalf("unlink = %v, %v", off, err)
	}
	if _, err := client.ListProjectBillingInfo(ctx, &pb.ListProjectBillingInfoRequest{Name: account}).Next(); !errors.Is(err, iterator.Done) {
		t.Fatalf("list unlinked projects = %v", err)
	}
}

func checkIAM(t *testing.T, ctx context.Context, client *billingapi.CloudBillingClient, account string) {
	t.Helper()
	req := &iampb.GetIamPolicyRequest{Resource: account}
	initial, err := client.GetIamPolicy(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	initial.Bindings = []*iampb.Binding{{Role: "roles/billing.viewer", Members: []string{"user:finance@example.com"}}}
	set, err := client.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: account, Policy: initial})
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.GetIamPolicy(ctx, req)
	if err != nil || !proto.Equal(set, got) || len(got.GetBindings()) != 1 {
		t.Fatalf("policy round trip = %v, %v", got, err)
	}
	test, err := client.TestIamPermissions(ctx, &iampb.TestIamPermissionsRequest{
		Resource: account, Permissions: []string{"billing.accounts.get"},
	})
	if err != nil || len(test.GetPermissions()) != 1 {
		t.Fatalf("test permissions = %v, %v", test, err)
	}
}

func TestBudgetsREST(t *testing.T) {
	ctx := t.Context()
	client, err := budgetsapi.NewBudgetRESTClient(ctx, billingClientOptions(t, "/billing_budgets")...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	spec := &budgetpb.Budget{
		DisplayName: "Monthly budget",
		Amount: &budgetpb.BudgetAmount{BudgetAmount: &budgetpb.BudgetAmount_SpecifiedAmount{
			SpecifiedAmount: &money.Money{Units: 100},
		}},
		ThresholdRules: []*budgetpb.ThresholdRule{{ThresholdPercent: 0.8}},
		NotificationsRule: &budgetpb.NotificationsRule{
			PubsubTopic: "projects/my-project/topics/budget", SchemaVersion: "1.0",
		},
	}
	created, err := client.CreateBudget(ctx, &budgetpb.CreateBudgetRequest{Parent: DefaultAccount, Budget: spec})
	if err != nil || created.GetAmount().GetSpecifiedAmount().GetCurrencyCode() != "USD" {
		t.Fatalf("create budget = %v, %v", created, err)
	}
	name := created.GetName()
	got, err := client.GetBudget(ctx, &budgetpb.GetBudgetRequest{Name: name})
	if err != nil || !proto.Equal(created, got) {
		t.Fatalf("get budget = %v, %v", got, err)
	}
	updated, err := client.UpdateBudget(ctx, &budgetpb.UpdateBudgetRequest{
		Budget:     &budgetpb.Budget{Name: name, DisplayName: "Updated", Etag: got.GetEtag()},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}},
	})
	want := proto.CloneOf(created)
	want.DisplayName, want.Etag = "Updated", updated.GetEtag()
	if err != nil || !proto.Equal(want, updated) || updated.GetEtag() == got.GetEtag() {
		t.Fatalf("update budget = %v, %v, want %v", updated, err, want)
	}
	if listed, err := client.ListBudgets(ctx, &budgetpb.ListBudgetsRequest{Parent: DefaultAccount}).Next(); err != nil || !proto.Equal(listed, updated) {
		t.Fatalf("list budgets = %v, %v", listed, err)
	}
	for range 2 {
		if err := client.DeleteBudget(ctx, &budgetpb.DeleteBudgetRequest{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	_, err = client.GetBudget(ctx, &budgetpb.GetBudgetRequest{Name: name})
	requireHTTPError(t, err, http.StatusNotFound)
	if _, err := client.ListBudgets(ctx, &budgetpb.ListBudgetsRequest{Parent: DefaultAccount}).Next(); !errors.Is(err, iterator.Done) {
		t.Fatalf("list after delete = %v", err)
	}
}

func requireHTTPError(t *testing.T, err error, code int) {
	t.Helper()
	var apiError *googleapi.Error
	if !errors.As(err, &apiError) || apiError.Code != code {
		t.Fatalf("HTTP error = %v, want status %d", err, code)
	}
}
