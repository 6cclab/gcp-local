package stack_test

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	iam "github.com/aws/aws-sdk-go-v2/service/iam"
	lambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	secretsmanager "github.com/aws/aws-sdk-go-v2/service/secretsmanager"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

// Under IAM enforcement, Secrets Manager can call a rotation function only
// when the function's resource policy allows secretsmanager.amazonaws.com.
func TestRotationNeedsTheFunctionsResourcePolicy(t *testing.T) {
	ctx := t.Context()
	var invocations atomic.Int32
	runtime := containerstest.New()
	runtime.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			invocations.Add(1)
			w.Write([]byte(`{}`))
		})
	}
	e := openIAM(t, "enforce", runtime)
	root := e.edge.Config()
	trust := `{"Statement":{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}}`
	role := mustOK[*iam.CreateRoleOutput](t)(e.iam(root).CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("rotator"), AssumeRolePolicyDocument: &trust})).Role
	functions := lambda.NewFromConfig(root, func(o *lambda.Options) { o.HTTPSignerV4 = e.signer })
	fn := mustOK[*lambda.CreateFunctionOutput](t)(functions.CreateFunction(ctx, &lambda.CreateFunctionInput{FunctionName: aws.String("rotate"),
		Role: role.Arn, PackageType: lambdatypes.PackageTypeImage, Code: &lambdatypes.FunctionCode{ImageUri: aws.String("test-image")}}))
	secrets := secretsmanager.NewFromConfig(root, func(o *secretsmanager.Options) { o.HTTPSignerV4 = e.signer })
	secret := mustOK[*secretsmanager.CreateSecretOutput](t)(secrets.CreateSecret(ctx, &secretsmanager.CreateSecretInput{Name: aws.String("db"), SecretString: aws.String("old")}))

	rotate := func() error {
		_, err := secrets.RotateSecret(ctx, &secretsmanager.RotateSecretInput{SecretId: secret.ARN, RotationLambdaARN: fn.FunctionArn})
		return err
	}
	wantAPI(t, rotate(), "AccessDeniedException",
		"Secrets Manager cannot invoke the specified Lambda function. Ensure that the function policy grants access to the principal secretsmanager.amazonaws.com.")
	if n := invocations.Load(); n != 0 {
		t.Fatalf("the function ran %d times before it allowed Secrets Manager", n)
	}

	mustOK[*lambda.AddPermissionOutput](t)(functions.AddPermission(ctx, &lambda.AddPermissionInput{FunctionName: aws.String("rotate"), StatementId: aws.String("sm"),
		Action: aws.String("lambda:InvokeFunction"), Principal: aws.String("secretsmanager.amazonaws.com"), SourceArn: secret.ARN}))
	if err := rotate(); err != nil {
		t.Fatalf("rotate after the permission: %v", err)
	}
	if n := invocations.Load(); n != 4 {
		t.Errorf("the function ran %d times, want one per step (4)", n)
	}
	described := mustOK[*secretsmanager.DescribeSecretOutput](t)(secrets.DescribeSecret(ctx, &secretsmanager.DescribeSecretInput{SecretId: secret.ARN}))
	if described.LastRotatedDate == nil || !aws.ToBool(described.RotationEnabled) {
		t.Errorf("describe = rotation enabled %v, last rotated %v", aws.ToBool(described.RotationEnabled), described.LastRotatedDate)
	}
}
