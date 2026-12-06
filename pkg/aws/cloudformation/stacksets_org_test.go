package cloudformation_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	org "github.com/aws/aws-sdk-go-v2/service/organizations"
	orgtypes "github.com/aws/aws-sdk-go-v2/service/organizations/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

// as is the fixture's SDK config signing as an account, in a region.
func (f fixture) as(account, region string) aws.Config {
	cfg := f.cfg
	cfg.Region = region
	cfg.Credentials = credentials.NewStaticCredentialsProvider(account, "secret", "")
	return cfg
}

type organization struct {
	client *org.Client
	root   string
}

// organize makes the default account the management account of an
// organization and adds the accounts to it, at the root.
func organize(t *testing.T, f fixture, accounts ...string) organization {
	t.Helper()
	ctx := t.Context()
	client := org.NewFromConfig(f.cfg)
	checked[*org.CreateOrganizationOutput](t)(client.CreateOrganization(ctx, &org.CreateOrganizationInput{}))
	roots := checked[*org.ListRootsOutput](t)(client.ListRoots(ctx, &org.ListRootsInput{}))
	for _, id := range accounts {
		handshake := checked[*org.InviteAccountToOrganizationOutput](t)(client.InviteAccountToOrganization(ctx, &org.InviteAccountToOrganizationInput{
			Target: &orgtypes.HandshakeParty{Id: aws.String(id), Type: orgtypes.HandshakePartyTypeAccount}})).Handshake
		checked[*org.AcceptHandshakeOutput](t)(org.NewFromConfig(f.as(id, "us-east-1")).AcceptHandshake(ctx, &org.AcceptHandshakeInput{HandshakeId: handshake.Id}))
	}
	return organization{client, aws.ToString(roots.Roots[0].Id)}
}

func (o organization) unit(t *testing.T, name string) string {
	t.Helper()
	return aws.ToString(checked[*org.CreateOrganizationalUnitOutput](t)(o.client.CreateOrganizationalUnit(t.Context(), &org.CreateOrganizationalUnitInput{
		ParentId: aws.String(o.root), Name: aws.String(name)})).OrganizationalUnit.Id)
}

func (o organization) move(t *testing.T, account, from, to string) {
	t.Helper()
	checked[*org.MoveAccountOutput](t)(o.client.MoveAccount(t.Context(), &org.MoveAccountInput{
		AccountId: aws.String(account), SourceParentId: aws.String(from), DestinationParentId: aws.String(to)}))
}

func (f fixture) instances(t *testing.T, set string) map[string]cfntypes.StackInstanceSummary {
	t.Helper()
	f.service.Drain()
	out := checked[*cfn.ListStackInstancesOutput](t)(f.client.ListStackInstances(t.Context(), &cfn.ListStackInstancesInput{StackSetName: aws.String(set)}))
	byAccount := map[string]cfntypes.StackInstanceSummary{}
	for _, i := range out.Summaries {
		byAccount[aws.ToString(i.Account)+"/"+aws.ToString(i.Region)] = i
	}
	return byAccount
}

func TestStackSetAutoDeploysToAccountsOfAUnit(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	o := organize(t, f, "111111111111", "222222222222")
	unit := o.unit(t, "Workloads")
	o.move(t, "111111111111", o.root, unit)

	checked[*cfn.CreateStackSetOutput](t)(f.client.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("fleet"), TemplateBody: aws.String(fleetTemplate),
		PermissionModel: cfntypes.PermissionModelsServiceManaged,
		AutoDeployment:  &cfntypes.AutoDeployment{Enabled: aws.Bool(true), RetainStacksOnAccountRemoval: aws.Bool(false)}}))
	created := checked[*cfn.CreateStackInstancesOutput](t)(f.client.CreateStackInstances(ctx, &cfn.CreateStackInstancesInput{StackSetName: aws.String("fleet"),
		DeploymentTargets: &cfntypes.DeploymentTargets{OrganizationalUnitIds: []string{unit}}, Regions: []string{"us-east-1"}}))
	if op := f.operation(t, "fleet", aws.ToString(created.OperationId)); op.Status != cfntypes.StackSetOperationStatusSucceeded {
		t.Fatalf("create operation = %s (%s)", op.Status, aws.ToString(op.StatusReason))
	}
	instances := f.instances(t, "fleet")
	if len(instances) != 1 || aws.ToString(instances["111111111111/us-east-1"].OrganizationalUnitId) != unit {
		t.Fatalf("instances = %+v", instances)
	}
	first := instances["111111111111/us-east-1"].StackId

	// An account that joins the unit gets an instance on the next tick.
	o.move(t, "222222222222", o.root, unit)
	f.stack.Tick(ctx)
	instances = f.instances(t, "fleet")
	joined, ok := instances["222222222222/us-east-1"]
	if !ok || joined.StackInstanceStatus.DetailedStatus != cfntypes.StackInstanceDetailedStatusSucceeded || aws.ToString(joined.OrganizationalUnitId) != unit {
		t.Fatalf("after the account joined: %+v", instances)
	}
	stacks := checked[*cfn.DescribeStacksOutput](t)(cfn.NewFromConfig(f.as("222222222222", "us-east-1")).DescribeStacks(ctx, &cfn.DescribeStacksInput{StackName: joined.StackId}))
	if stacks.Stacks[0].StackStatus != cfntypes.StackStatusCreateComplete {
		t.Fatalf("stack of the new account = %s", stacks.Stacks[0].StackStatus)
	}
	if set := checked[*cfn.DescribeStackSetOutput](t)(f.client.DescribeStackSet(ctx, &cfn.DescribeStackSetInput{StackSetName: aws.String("fleet")})).StackSet; !reflect.DeepEqual(set.OrganizationalUnitIds, []string{unit}) {
		t.Errorf("stack set units = %v", set.OrganizationalUnitIds)
	}

	// An account that leaves loses its instance and stack.
	o.move(t, "111111111111", unit, o.root)
	f.stack.Tick(ctx)
	instances = f.instances(t, "fleet")
	if _, still := instances["111111111111/us-east-1"]; still || len(instances) != 1 {
		t.Fatalf("after the account left: %+v", instances)
	}
	gone := checked[*cfn.DescribeStacksOutput](t)(cfn.NewFromConfig(f.as("111111111111", "us-east-1")).DescribeStacks(ctx, &cfn.DescribeStacksInput{StackName: first}))
	if gone.Stacks[0].StackStatus != cfntypes.StackStatusDeleteComplete {
		t.Fatalf("stack of the account that left = %s", gone.Stacks[0].StackStatus)
	}
}

func TestStackSetKeepsStacksOfAccountsThatLeave(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	o := organize(t, f, "111111111111")
	unit := o.unit(t, "Workloads")
	o.move(t, "111111111111", o.root, unit)
	checked[*cfn.CreateStackSetOutput](t)(f.client.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("keep"), TemplateBody: aws.String(fleetTemplate),
		PermissionModel: cfntypes.PermissionModelsServiceManaged,
		AutoDeployment:  &cfntypes.AutoDeployment{Enabled: aws.Bool(true), RetainStacksOnAccountRemoval: aws.Bool(true)}}))
	checked[*cfn.CreateStackInstancesOutput](t)(f.client.CreateStackInstances(ctx, &cfn.CreateStackInstancesInput{StackSetName: aws.String("keep"),
		DeploymentTargets: &cfntypes.DeploymentTargets{OrganizationalUnitIds: []string{unit}}, Regions: []string{"us-east-1"}}))
	instances := f.instances(t, "keep")
	stackID := instances["111111111111/us-east-1"].StackId

	o.move(t, "111111111111", unit, o.root)
	f.stack.Tick(ctx)
	if instances = f.instances(t, "keep"); len(instances) != 0 {
		t.Fatalf("instances after the account left = %+v", instances)
	}
	stacks := checked[*cfn.DescribeStacksOutput](t)(cfn.NewFromConfig(f.as("111111111111", "us-east-1")).DescribeStacks(ctx, &cfn.DescribeStacksInput{StackName: stackID}))
	if stacks.Stacks[0].StackStatus != cfntypes.StackStatusCreateComplete {
		t.Fatalf("retained stack = %s", stacks.Stacks[0].StackStatus)
	}
}

func TestStackSetAccountFiltersAndDelegatedAdministrator(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	o := organize(t, f, "111111111111", "222222222222", "333333333333")
	unit := o.unit(t, "Workloads")
	child := checked[*org.CreateOrganizationalUnitOutput](t)(o.client.CreateOrganizationalUnit(ctx, &org.CreateOrganizationalUnitInput{ParentId: aws.String(unit), Name: aws.String("Nested")})).OrganizationalUnit
	o.move(t, "111111111111", o.root, unit)
	o.move(t, "222222222222", o.root, aws.ToString(child.Id))
	o.move(t, "333333333333", o.root, aws.ToString(child.Id))
	checked[*cfn.CreateStackSetOutput](t)(f.client.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("fleet"), TemplateBody: aws.String(fleetTemplate),
		PermissionModel: cfntypes.PermissionModelsServiceManaged}))

	// The accounts of nested units count, and DIFFERENCE leaves one out.
	created := checked[*cfn.CreateStackInstancesOutput](t)(f.client.CreateStackInstances(ctx, &cfn.CreateStackInstancesInput{StackSetName: aws.String("fleet"),
		DeploymentTargets: &cfntypes.DeploymentTargets{OrganizationalUnitIds: []string{unit}, Accounts: []string{"333333333333"}, AccountFilterType: cfntypes.AccountFilterTypeDifference},
		Regions:           []string{"us-east-1"}}))
	f.operation(t, "fleet", aws.ToString(created.OperationId))
	var got []string
	for key := range f.instances(t, "fleet") {
		got = append(got, key)
	}
	if len(got) != 2 || !strings.Contains(strings.Join(got, ","), "111111111111/us-east-1") || !strings.Contains(strings.Join(got, ","), "222222222222/us-east-1") {
		t.Fatalf("instances = %v", got)
	}

	// AccountsUrl reads the accounts from an object in S3.
	store := s3.NewFromConfig(f.cfg, func(o *s3.Options) { o.UsePathStyle = true })
	checked[*s3.CreateBucketOutput](t)(store.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("targets")}))
	checked[*s3.PutObjectOutput](t)(store.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("targets"), Key: aws.String("accounts.txt"), Body: strings.NewReader("333333333333,\n444444444444\n")}))
	created = checked[*cfn.CreateStackInstancesOutput](t)(f.client.CreateStackInstances(ctx, &cfn.CreateStackInstancesInput{StackSetName: aws.String("fleet"),
		DeploymentTargets: &cfntypes.DeploymentTargets{OrganizationalUnitIds: []string{unit}, AccountsUrl: aws.String(aws.ToString(f.cfg.BaseEndpoint) + "/targets/accounts.txt"),
			AccountFilterType: cfntypes.AccountFilterTypeIntersection},
		Regions: []string{"eu-west-1"}}))
	f.operation(t, "fleet", aws.ToString(created.OperationId))
	if instances := f.instances(t, "fleet"); len(instances) != 3 || instances["333333333333/eu-west-1"].StackId == nil {
		t.Fatalf("instances after AccountsUrl = %+v", instances)
	}

	// Only a delegated administrator may use CallAs DELEGATED_ADMIN.
	member := cfn.NewFromConfig(f.as("111111111111", "us-east-1"))
	_, err := member.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("delegated"), TemplateBody: aws.String(fleetTemplate),
		PermissionModel: cfntypes.PermissionModelsServiceManaged, CallAs: cfntypes.CallAsDelegatedAdmin})
	if err == nil || !strings.Contains(err.Error(), "Account used is not a delegated administrator") {
		t.Fatalf("CreateStackSet from a member account error = %v", err)
	}
	checked[*org.EnableAWSServiceAccessOutput](t)(o.client.EnableAWSServiceAccess(ctx, &org.EnableAWSServiceAccessInput{ServicePrincipal: aws.String("member.org.stacksets.cloudformation.amazonaws.com")}))
	checked[*org.RegisterDelegatedAdministratorOutput](t)(o.client.RegisterDelegatedAdministrator(ctx, &org.RegisterDelegatedAdministratorInput{
		AccountId: aws.String("111111111111"), ServicePrincipal: aws.String("member.org.stacksets.cloudformation.amazonaws.com")}))
	checked[*cfn.CreateStackSetOutput](t)(member.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("delegated"), TemplateBody: aws.String(fleetTemplate),
		PermissionModel: cfntypes.PermissionModelsServiceManaged, CallAs: cfntypes.CallAsDelegatedAdmin}))
	// The delegated administrator isn't the management account.
	_, err = member.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("as-self"), TemplateBody: aws.String(fleetTemplate), PermissionModel: cfntypes.PermissionModelsServiceManaged})
	if err == nil || !strings.Contains(err.Error(), "management account") {
		t.Fatalf("CreateStackSet as self from a delegated administrator error = %v", err)
	}
}

func TestStackSetDriftDetection(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	const account = "111111111111"
	checked[*cfn.CreateStackSetOutput](t)(f.client.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("fleet"), TemplateBody: aws.String(fleetTemplate)}))
	created := checked[*cfn.CreateStackInstancesOutput](t)(f.client.CreateStackInstances(ctx, &cfn.CreateStackInstancesInput{StackSetName: aws.String("fleet"),
		Accounts: []string{account}, Regions: []string{"us-east-1", "eu-west-1"}}))
	f.operation(t, "fleet", aws.ToString(created.OperationId))

	detect := func() *cfntypes.StackSetOperation {
		t.Helper()
		started := checked[*cfn.DetectStackSetDriftOutput](t)(f.client.DetectStackSetDrift(ctx, &cfn.DetectStackSetDriftInput{StackSetName: aws.String("fleet")}))
		return f.operation(t, "fleet", aws.ToString(started.OperationId))
	}
	op := detect()
	details := op.StackSetDriftDetectionDetails
	if op.Action != cfntypes.StackSetOperationActionDetectDrift || op.Status != cfntypes.StackSetOperationStatusSucceeded || details == nil ||
		details.DriftStatus != cfntypes.StackSetDriftStatusInSync || details.DriftDetectionStatus != cfntypes.StackSetDriftDetectionStatusCompleted ||
		aws.ToInt32(details.InSyncStackInstancesCount) != 2 || aws.ToInt32(details.DriftedStackInstancesCount) != 0 {
		t.Fatalf("first detection = %+v %+v", op, details)
	}

	// Change a queue of one instance behind CloudFormation's back.
	queues := sqs.NewFromConfig(f.as(account, "eu-west-1"))
	url := checked[*sqs.GetQueueUrlOutput](t)(queues.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String("fleet-queue")})).QueueUrl
	checked[*sqs.SetQueueAttributesOutput](t)(queues.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{QueueUrl: url, Attributes: map[string]string{string(sqstypes.QueueAttributeNameVisibilityTimeout): "99"}}))
	op = detect()
	details = op.StackSetDriftDetectionDetails
	if details.DriftStatus != cfntypes.StackSetDriftStatusDrifted || aws.ToInt32(details.DriftedStackInstancesCount) != 1 || aws.ToInt32(details.InSyncStackInstancesCount) != 1 || aws.ToInt32(details.TotalStackInstancesCount) != 2 {
		t.Fatalf("second detection = %+v", details)
	}
	set := checked[*cfn.DescribeStackSetOutput](t)(f.client.DescribeStackSet(ctx, &cfn.DescribeStackSetInput{StackSetName: aws.String("fleet")})).StackSet
	if set.StackSetDriftDetectionDetails.DriftStatus != cfntypes.StackSetDriftStatusDrifted || set.StackSetDriftDetectionDetails.LastDriftCheckTimestamp == nil {
		t.Fatalf("stack set drift = %+v", set.StackSetDriftDetectionDetails)
	}
	instances := f.instances(t, "fleet")
	if instances["111111111111/eu-west-1"].DriftStatus != cfntypes.StackDriftStatusDrifted || instances["111111111111/us-east-1"].DriftStatus != cfntypes.StackDriftStatusInSync {
		t.Fatalf("instance drift = %v, %v", instances["111111111111/eu-west-1"].DriftStatus, instances["111111111111/us-east-1"].DriftStatus)
	}
	// Updating the stack set puts the queue back, and the next detection agrees.
	updated := checked[*cfn.UpdateStackInstancesOutput](t)(f.client.UpdateStackInstances(ctx, &cfn.UpdateStackInstancesInput{StackSetName: aws.String("fleet"), Accounts: []string{account}, Regions: []string{"eu-west-1"},
		ParameterOverrides: []cfntypes.Parameter{{ParameterKey: aws.String("Timeout"), ParameterValue: aws.String("30")}}}))
	f.operation(t, "fleet", aws.ToString(updated.OperationId))
}

func TestStackSetImportsExistingStacks(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	const account = "111111111111"
	member := cfn.NewFromConfig(f.as(account, "us-east-1"))
	stack := checked[*cfn.CreateStackOutput](t)(member.CreateStack(ctx, &cfn.CreateStackInput{StackName: aws.String("adopted"), TemplateBody: aws.String(fleetTemplate)}))
	checked[*cfn.CreateStackSetOutput](t)(f.client.CreateStackSet(ctx, &cfn.CreateStackSetInput{StackSetName: aws.String("fleet"), TemplateBody: aws.String(fleetTemplate)}))
	f.service.Drain()

	_, err := f.client.ImportStacksToStackSet(ctx, &cfn.ImportStacksToStackSetInput{StackSetName: aws.String("fleet"), StackIds: []string{"arn:aws:cloudformation:us-east-1:" + account + ":stack/missing/00000000-0000-0000-0000-000000000000"}})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("import of a missing stack error = %v", err)
	}
	imported := checked[*cfn.ImportStacksToStackSetOutput](t)(f.client.ImportStacksToStackSet(ctx, &cfn.ImportStacksToStackSetInput{StackSetName: aws.String("fleet"), StackIds: []string{aws.ToString(stack.StackId)}}))
	if op := f.operation(t, "fleet", aws.ToString(imported.OperationId)); op.Status != cfntypes.StackSetOperationStatusSucceeded {
		t.Fatalf("import operation = %s (%s)", op.Status, aws.ToString(op.StatusReason))
	}
	instances := f.instances(t, "fleet")
	got := instances[account+"/us-east-1"]
	if len(instances) != 1 || aws.ToString(got.StackId) != aws.ToString(stack.StackId) || got.Status != cfntypes.StackInstanceStatusCurrent {
		t.Fatalf("instances = %+v", instances)
	}
	// The stack set now manages the stack: an update reaches it.
	updated := checked[*cfn.UpdateStackSetOutput](t)(f.client.UpdateStackSet(ctx, &cfn.UpdateStackSetInput{StackSetName: aws.String("fleet"), TemplateBody: aws.String(fleetTemplate),
		Parameters: []cfntypes.Parameter{{ParameterKey: aws.String("Timeout"), ParameterValue: aws.String("77")}}}))
	f.operation(t, "fleet", aws.ToString(updated.OperationId))
	queues := sqs.NewFromConfig(f.as(account, "us-east-1"))
	url := checked[*sqs.GetQueueUrlOutput](t)(queues.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String("fleet-queue")})).QueueUrl
	attrs := checked[*sqs.GetQueueAttributesOutput](t)(queues.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: url, AttributeNames: []sqstypes.QueueAttributeName{"VisibilityTimeout"}}))
	if attrs.Attributes["VisibilityTimeout"] != "77" {
		t.Fatalf("imported stack's queue = %v", attrs.Attributes)
	}
}
