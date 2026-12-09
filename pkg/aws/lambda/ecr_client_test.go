package lambda_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func TestECRImageSource(t *testing.T) {
	fake := containerstest.New()
	_, _, c := setup(t, lambda.Options{Runtime: fake, Endpoint: func() string { return "http://localhost:4566" }})
	ctx := t.Context()
	create := func(image string) error {
		_, err := c.CreateFunction(ctx, &sdk.CreateFunctionInput{
			FunctionName: aws.String("worker"), Role: aws.String(role), PackageType: types.PackageTypeImage,
			Code: &types.FunctionCode{ImageUri: aws.String(image)},
		})
		return err
	}
	err := create("123456789012.dkr.ecr.us-east-1.amazonaws.com/team/worker:v1")
	var invalid *types.InvalidParameterValueException
	if !errors.As(err, &invalid) || !strings.Contains(err.Error(), "Push image") ||
		!strings.Contains(err.Error(), "aws-local's ECR") {
		t.Fatalf("private ECR image: %v", err)
	}
	if len(fake.Pulls) != 0 {
		t.Fatalf("pulled remote ECR image: %v", fake.Pulls)
	}
	image := "localhost:4566/000000000000/us-east-1/team/worker:v1"
	if err := create(image); err != nil {
		t.Fatal(err)
	}
	out, err := c.Invoke(ctx, &sdk.InvokeInput{FunctionName: aws.String("worker"), Payload: []byte("{}")})
	if err != nil || out.FunctionError != nil {
		t.Fatalf("invoke: %+v, %v", out, err)
	}
	if len(fake.Pulls) != 1 || fake.Pulls[0] != image {
		t.Fatalf("pulls: %v, want %s", fake.Pulls, image)
	}
}
