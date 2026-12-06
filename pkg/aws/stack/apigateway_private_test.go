package stack_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	gwtypes "github.com/aws/aws-sdk-go-v2/service/apigateway/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// A private API is served to requests that name a VPC endpoint, and the
// endpoint has to exist in EC2.
func TestPrivateAPIChecksTheVPCEndpointAgainstEC2(t *testing.T) {
	_, edge, _ := open(t)
	ctx := t.Context()
	compute := ec2.NewFromConfig(edge.Config())
	vpc := mustOK[*ec2.CreateVpcOutput](t)(compute.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")})).Vpc
	endpoint := mustOK[*ec2.CreateVpcEndpointOutput](t)(compute.CreateVpcEndpoint(ctx, &ec2.CreateVpcEndpointInput{VpcId: vpc.VpcId,
		ServiceName: aws.String("com.amazonaws.us-east-1.execute-api"), VpcEndpointType: ec2types.VpcEndpointTypeGateway})).VpcEndpoint
	id := aws.ToString(endpoint.VpcEndpointId)

	gw := apigw.NewFromConfig(edge.Config())
	policy := `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"execute-api:Invoke","Resource":"execute-api:/*","Condition":{"StringEquals":{"aws:SourceVpc":"` + aws.ToString(vpc.VpcId) + `"}}}]}`
	api := mustOK[*apigw.CreateRestApiOutput](t)(gw.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("internal"), Policy: aws.String(policy),
		EndpointConfiguration: &gwtypes.EndpointConfiguration{Types: []gwtypes.EndpointType{gwtypes.EndpointTypePrivate}}}))
	res := mustOK[*apigw.CreateResourceOutput](t)(gw.CreateResource(ctx, &apigw.CreateResourceInput{RestApiId: api.Id, ParentId: api.RootResourceId, PathPart: aws.String("hello")}))
	get := aws.String("GET")
	mustOK[*apigw.PutMethodOutput](t)(gw.PutMethod(ctx, &apigw.PutMethodInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get, AuthorizationType: aws.String("NONE")}))
	mustOK[*apigw.PutIntegrationOutput](t)(gw.PutIntegration(ctx, &apigw.PutIntegrationInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get, Type: gwtypes.IntegrationTypeMock,
		RequestTemplates: map[string]string{"application/json": `{"statusCode":200}`}}))
	mustOK[*apigw.PutMethodResponseOutput](t)(gw.PutMethodResponse(ctx, &apigw.PutMethodResponseInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get, StatusCode: aws.String("200")}))
	mustOK[*apigw.PutIntegrationResponseOutput](t)(gw.PutIntegrationResponse(ctx, &apigw.PutIntegrationResponseInput{RestApiId: api.Id, ResourceId: res.Id, HttpMethod: get, StatusCode: aws.String("200"),
		ResponseTemplates: map[string]string{"application/json": `{"private":true}`}}))
	mustOK[*apigw.CreateDeploymentOutput](t)(gw.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: api.Id, StageName: aws.String("prod")}))

	call := func(host string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, "GET", edge.URL+"/prod/hello", nil)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	apiID := aws.ToString(api.Id)
	if status, body := call(apiID + "-" + id + ".execute-api.us-east-1.localhost"); status != 200 || body != `{"private":true}` {
		t.Errorf("through the endpoint EC2 has: %d %s", status, body)
	}
	if status, body := call(apiID + "-vpce-0123456789abcdef0.execute-api.us-east-1.localhost"); status != 403 {
		t.Errorf("through an endpoint EC2 doesn't have: %d %s", status, body)
	}
	if status, body := call(apiID + ".execute-api.us-east-1.localhost"); status != 403 {
		t.Errorf("through the public name: %d %s", status, body)
	}
}
