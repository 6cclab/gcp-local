package cloudformation_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

func TestTypeRegistry(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()

	public := checked[*cfn.ListTypesOutput](t)(f.client.ListTypes(ctx, &cfn.ListTypesInput{Visibility: cfntypes.VisibilityPublic, Filters: &cfntypes.TypeFilters{TypeNamePrefix: aws.String("AWS::SQS::")}}))
	if len(public.TypeSummaries) != 2 || aws.ToString(public.TypeSummaries[0].TypeName) != "AWS::SQS::Queue" {
		t.Fatalf("public SQS types = %+v", public.TypeSummaries)
	}
	described := checked[*cfn.DescribeTypeOutput](t)(f.client.DescribeType(ctx, &cfn.DescribeTypeInput{Type: cfntypes.RegistryTypeResource, TypeName: aws.String("AWS::SQS::Queue")}))
	if described.Visibility != cfntypes.VisibilityPublic || described.DeprecatedStatus != cfntypes.DeprecatedStatusLive || !strings.HasSuffix(aws.ToString(described.Arn), "type/resource/AWS-SQS-Queue/00000001") {
		t.Errorf("AWS::SQS::Queue = %+v", described)
	}
	private := checked[*cfn.ListTypesOutput](t)(f.client.ListTypes(ctx, &cfn.ListTypesInput{}))
	if len(private.TypeSummaries) != 0 {
		t.Fatalf("private types before registering = %+v", private.TypeSummaries)
	}

	registered := checked[*cfn.RegisterTypeOutput](t)(f.client.RegisterType(ctx, &cfn.RegisterTypeInput{Type: cfntypes.RegistryTypeHook, TypeName: aws.String("MyOrg::Policy::Check"),
		SchemaHandlerPackage: aws.String("s3://hooks/check-v1.zip")}))
	registration := checked[*cfn.DescribeTypeRegistrationOutput](t)(f.client.DescribeTypeRegistration(ctx, &cfn.DescribeTypeRegistrationInput{RegistrationToken: registered.RegistrationToken}))
	if registration.ProgressStatus != cfntypes.RegistrationStatusComplete {
		t.Fatalf("registration = %+v", registration)
	}
	checked[*cfn.RegisterTypeOutput](t)(f.client.RegisterType(ctx, &cfn.RegisterTypeInput{Type: cfntypes.RegistryTypeHook, TypeName: aws.String("MyOrg::Policy::Check"),
		SchemaHandlerPackage: aws.String("s3://hooks/check-v2.zip")}))
	versions := checked[*cfn.ListTypeVersionsOutput](t)(f.client.ListTypeVersions(ctx, &cfn.ListTypeVersionsInput{Type: cfntypes.RegistryTypeHook, TypeName: aws.String("MyOrg::Policy::Check")}))
	if len(versions.TypeVersionSummaries) != 2 || !aws.ToBool(versions.TypeVersionSummaries[0].IsDefaultVersion) {
		t.Fatalf("versions = %+v", versions.TypeVersionSummaries)
	}
	checked[*cfn.SetTypeDefaultVersionOutput](t)(f.client.SetTypeDefaultVersion(ctx, &cfn.SetTypeDefaultVersionInput{Type: cfntypes.RegistryTypeHook, TypeName: aws.String("MyOrg::Policy::Check"), VersionId: aws.String("00000002")}))
	hook := checked[*cfn.DescribeTypeOutput](t)(f.client.DescribeType(ctx, &cfn.DescribeTypeInput{Type: cfntypes.RegistryTypeHook, TypeName: aws.String("MyOrg::Policy::Check")}))
	if aws.ToString(hook.DefaultVersionId) != "00000002" || hook.Visibility != cfntypes.VisibilityPrivate || !aws.ToBool(hook.IsDefaultVersion) {
		t.Errorf("hook = %+v", hook)
	}

	configured := checked[*cfn.SetTypeConfigurationOutput](t)(f.client.SetTypeConfiguration(ctx, &cfn.SetTypeConfigurationInput{Type: cfntypes.ThirdPartyTypeHook, TypeName: aws.String("MyOrg::Policy::Check"),
		Configuration: aws.String(`{"CloudFormationConfiguration":{"HookConfiguration":{"TargetStacks":"ALL","FailureMode":"WARN"}}}`)}))
	batch := checked[*cfn.BatchDescribeTypeConfigurationsOutput](t)(f.client.BatchDescribeTypeConfigurations(ctx, &cfn.BatchDescribeTypeConfigurationsInput{
		TypeConfigurationIdentifiers: []cfntypes.TypeConfigurationIdentifier{{TypeConfigurationArn: configured.ConfigurationArn}, {TypeConfigurationArn: aws.String("arn:aws:cloudformation:us-east-1:000000000000:type-configuration/hook/Nope/default")}}}))
	if len(batch.TypeConfigurations) != 1 || !strings.Contains(aws.ToString(batch.TypeConfigurations[0].Configuration), "WARN") || len(batch.Errors) != 1 {
		t.Errorf("batch = %+v", batch)
	}
	// Hooks are stored and never run, so a stack that matches one still deploys and has no results.
	f.create(t, "hooked", "Resources: {Queue: {Type: AWS::SQS::Queue}}")
	f.describe(t, "hooked", "CREATE_COMPLETE")
	results := checked[*cfn.ListHookResultsOutput](t)(f.client.ListHookResults(ctx, &cfn.ListHookResultsInput{TargetType: cfntypes.ListHookResultsTargetTypeStack, TargetId: aws.String("hooked")}))
	if len(results.HookResults) != 0 {
		t.Errorf("hook results = %+v", results.HookResults)
	}

	activated := checked[*cfn.ActivateTypeOutput](t)(f.client.ActivateType(ctx, &cfn.ActivateTypeInput{Type: cfntypes.ThirdPartyTypeResource,
		PublicTypeArn: aws.String("arn:aws:cloudformation:us-east-1::type/resource/Vendor-Tools-Widget"), TypeNameAlias: aws.String("Mine::Tools::Widget")}))
	if !strings.HasSuffix(aws.ToString(activated.Arn), ":type/resource/Mine-Tools-Widget") {
		t.Errorf("activated type ARN = %s", aws.ToString(activated.Arn))
	}
	private = checked[*cfn.ListTypesOutput](t)(f.client.ListTypes(ctx, &cfn.ListTypesInput{}))
	if len(private.TypeSummaries) != 2 {
		t.Errorf("private types = %+v", private.TypeSummaries)
	}
	checked[*cfn.DeactivateTypeOutput](t)(f.client.DeactivateType(ctx, &cfn.DeactivateTypeInput{Arn: activated.Arn}))
	checked[*cfn.DeregisterTypeOutput](t)(f.client.DeregisterType(ctx, &cfn.DeregisterTypeInput{Type: cfntypes.RegistryTypeHook, TypeName: aws.String("MyOrg::Policy::Check")}))
	if _, err := f.client.DescribeType(ctx, &cfn.DescribeTypeInput{Type: cfntypes.RegistryTypeHook, TypeName: aws.String("MyOrg::Policy::Check")}); err == nil || !strings.Contains(err.Error(), "TypeNotFoundException") {
		t.Errorf("DescribeType after deregistering error = %v", err)
	}
}
