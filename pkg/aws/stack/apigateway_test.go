package stack_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	"github.com/aws/aws-sdk-go-v2/service/apigateway/types"

	"github.com/6cclab/stackyard/pkg/aws/stack"
)

// API Gateway is wired into the edge: the control plane answers signed
// apigateway calls, and a deployed stage is served by host, by path, and by
// LocalStack's path. Without a Cognito service, a Cognito-authorized method
// answers 500 instead of failing at startup.
func TestAPIGatewayServedThroughTheStack(t *testing.T) {
	st, edge, _ := open(t)
	if _, ok := stack.Lookup[any](st, "apigateway"); !ok {
		t.Fatal("apigateway isn't provided by the stack")
	}
	if _, ok := stack.Lookup[interface{ NoSuchMethod() }](st, "apigateway"); ok {
		t.Error("Lookup returned a service of the wrong type")
	}
	ctx := context.Background()
	c := apigw.NewFromConfig(edge.Config())
	api, err := c.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("wired")})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.CreateResource(ctx, &apigw.CreateResourceInput{RestApiId: api.Id, ParentId: api.RootResourceId, PathPart: aws.String("hi")})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []error{
		func() error {
			_, err := c.PutMethod(ctx, &apigw.PutMethodInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: aws.String("GET"), AuthorizationType: aws.String("NONE")})
			return err
		}(),
		func() error {
			_, err := c.PutIntegration(ctx, &apigw.PutIntegrationInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: aws.String("GET"), Type: types.IntegrationTypeMock,
				RequestTemplates: map[string]string{"application/json": `{"statusCode": 200}`}})
			return err
		}(),
		func() error {
			_, err := c.PutIntegrationResponse(ctx, &apigw.PutIntegrationResponseInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: aws.String("GET"), StatusCode: aws.String("200"),
				ResponseTemplates: map[string]string{"application/json": `{"hi": "there"}`}})
			return err
		}(),
		func() error {
			_, err := c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: api.Id, StageName: aws.String("dev")})
			return err
		}(),
	} {
		if step != nil {
			t.Fatal(step)
		}
	}
	for name, req := range map[string]func() *http.Request{
		"host": func() *http.Request {
			r, _ := http.NewRequest("GET", edge.URL+"/dev/hi", nil)
			r.Host = aws.ToString(api.Id) + ".execute-api.us-east-1.localhost"
			return r
		},
		"path": func() *http.Request {
			r, _ := http.NewRequest("GET", edge.URL+"/_aws-local/execute-api/"+aws.ToString(api.Id)+"/dev/hi", nil)
			return r
		},
		"LocalStack path": func() *http.Request {
			r, _ := http.NewRequest("GET", edge.URL+"/restapis/"+aws.ToString(api.Id)+"/dev/_user_request_/hi", nil)
			return r
		},
	} {
		res, err := http.DefaultClient.Do(req())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(body), `{"hi": "there"}`) {
			t.Errorf("%s: %d %s", name, res.StatusCode, body)
		}
	}
	// The control plane's own /restapis path still reaches the service when signed.
	if _, err := c.GetRestApi(ctx, &apigw.GetRestApiInput{RestApiId: api.Id}); err != nil {
		t.Errorf("GetRestApi after the path-match route: %v", err)
	}
}
