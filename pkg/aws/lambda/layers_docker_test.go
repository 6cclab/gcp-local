package lambda_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/lambda"
	"github.com/6cclab/stackyard/pkg/containers"
)

func TestDockerLambdaLayer(t *testing.T) {
	if os.Getenv("STACKYARD_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker: set STACKYARD_DOCKER_TESTS=1")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	docker := &containers.Docker{}
	if err := docker.Available(ctx); err != nil {
		t.Skipf("Docker unavailable: %v", err)
	}
	_, _, client := setup(t, lambda.Options{Runtime: docker, Now: awstest.NewClock().Now})
	layer := must[*sdk.PublishLayerVersionOutput](t)(client.PublishLayerVersion(ctx, &sdk.PublishLayerVersionInput{
		LayerName: aws.String("python-layer"),
		Content:   &types.LayerVersionContentInput{ZipFile: archive(t, "python/layer_module.py", "MESSAGE = 'hello from /opt'\n")},
	}))
	fn := input("imports-layer", &types.FunctionCode{ZipFile: archive(t, "main.py", `from layer_module import MESSAGE

def handler(event, context):
    return MESSAGE
`)})
	fn.Layers, fn.Timeout = []string{*layer.LayerVersionArn}, aws.Int32(90)
	must[*sdk.CreateFunctionOutput](t)(client.CreateFunction(ctx, fn))
	out := must[*sdk.InvokeOutput](t)(client.Invoke(ctx, &sdk.InvokeInput{FunctionName: fn.FunctionName}))
	if aws.ToString(out.FunctionError) != "" || string(out.Payload) != `"hello from /opt"` {
		t.Fatalf("invoke with Python layer = %s (%s)", out.Payload, aws.ToString(out.FunctionError))
	}
}
