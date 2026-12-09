package cloudformation_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	gw "github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cognito "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	idptypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

func TestCloudFormationHTTPAPI(t *testing.T) {
	const body = `
Resources:
  Pool:
    Type: AWS::Cognito::UserPool
    Properties: {UserPoolName: http-stack-pool}
  Client:
    Type: AWS::Cognito::UserPoolClient
    Properties:
      UserPoolId: !Ref Pool
      ClientName: http-stack-client
      GenerateSecret: false
      ExplicitAuthFlows: [ALLOW_USER_PASSWORD_AUTH, ALLOW_REFRESH_TOKEN_AUTH]
  Function:
    Type: AWS::Lambda::Function
    Properties:
      Runtime: python3.13
      Handler: index.handler
      Role: arn:aws:iam::000000000000:role/example
      Code: {ZipFile: 'def handler(event, context): return event'}
  Api:
    Type: AWS::ApiGatewayV2::Api
    Properties:
      Name: stack-http
      ProtocolType: HTTP
      CorsConfiguration: {AllowOrigins: ['https://example.test'], AllowMethods: [GET]}
  Jwt:
    Type: AWS::ApiGatewayV2::Authorizer
    Properties:
      ApiId: !GetAtt Api.ApiId
      Name: cognito-jwt
      AuthorizerType: JWT
      IdentitySource: ['$request.header.Authorization']
      JwtConfiguration: {Issuer: !GetAtt Pool.ProviderURL, Audience: [!Ref Client]}
  Request:
    Type: AWS::ApiGatewayV2::Authorizer
    Properties:
      ApiId: !Ref Api
      Name: lambda-request
      AuthorizerType: REQUEST
      IdentitySource: ['$request.header.Authorization']
      AuthorizerUri: !Sub 'arn:aws:apigateway:${AWS::Region}:lambda:path/2015-03-31/functions/${Function.Arn}/invocations'
      AuthorizerPayloadFormatVersion: '2.0'
      EnableSimpleResponses: true
  Integration:
    Type: AWS::ApiGatewayV2::Integration
    Properties:
      ApiId: !Ref Api
      IntegrationType: AWS_PROXY
      IntegrationMethod: POST
      IntegrationUri: !GetAtt Function.Arn
      PayloadFormatVersion: '2.0'
  Route:
    Type: AWS::ApiGatewayV2::Route
    Properties:
      ApiId: !Ref Api
      RouteKey: GET /ping
      AuthorizationType: JWT
      AuthorizerId: !GetAtt Jwt.AuthorizerId
      Target: !Sub 'integrations/${Integration.IntegrationId}'
  Stage:
    Type: AWS::ApiGatewayV2::Stage
    DependsOn: Route
    Properties:
      ApiId: !Ref Api
      StageName: $default
      AutoDeploy: true
      StageVariables: {Environment: test}
      DefaultRouteSettings: {DetailedMetricsEnabled: true}
      RouteSettings: {'GET /ping': {ThrottlingBurstLimit: 50}}
      AccessLogSettings:
        DestinationArn: arn:aws:logs:us-east-1:000000000000:log-group:http-stack
        Format: '$context.requestId'
      Tags: {environment: test}
  Manual:
    Type: AWS::ApiGatewayV2::Stage
    Properties: {ApiId: !Ref Api, StageName: manual}
  Deployment:
    Type: AWS::ApiGatewayV2::Deployment
    DependsOn: Route
    Properties: {ApiId: !Ref Api, StageName: !Ref Manual, Description: snapshot}
  IntegrationResponse:
    Type: AWS::ApiGatewayV2::IntegrationResponse
    Properties:
      ApiId: !Ref Api
      IntegrationId: !Ref Integration
      IntegrationResponseKey: $default
  RouteResponse:
    Type: AWS::ApiGatewayV2::RouteResponse
    Properties:
      ApiId: !Ref Api
      RouteId: !GetAtt Route.RouteId
      RouteResponseKey: $default
  Domain:
    Type: AWS::ApiGatewayV2::DomainName
    Properties:
      DomainName: api.example.test
      DomainNameConfigurations: [{EndpointType: REGIONAL, SecurityPolicy: TLS_1_2}]
  Mapping:
    Type: AWS::ApiGatewayV2::ApiMapping
    Properties: {DomainName: !Ref Domain, ApiId: !Ref Api, Stage: !Ref Stage, ApiMappingKey: test}
Outputs:
  ApiEndpoint: {Value: !GetAtt Api.ApiEndpoint}
  DeploymentId: {Value: !GetAtt Deployment.DeploymentId}
  MappingId: {Value: !GetAtt Mapping.ApiMappingId}
  IntegrationResponseId: {Value: !GetAtt IntegrationResponse.IntegrationResponseId}
  RouteResponseId: {Value: !GetAtt RouteResponse.RouteResponseId}
  RegionalDomainName: {Value: !GetAtt Domain.RegionalDomainName}
  RegionalHostedZoneId: {Value: !GetAtt Domain.RegionalHostedZoneId}
  DomainNameArn: {Value: !GetAtt Domain.DomainNameArn}
`
	fake := containerstest.New()
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var event struct {
				Version, RawPath, RouteKey string
				StageVariables             map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil || event.Version != "2.0" ||
				event.RawPath != "/ping" || event.RouteKey != "GET /ping" || event.StageVariables["Environment"] != "test" {
				io.WriteString(w, `{"statusCode":500,"body":"unexpected proxy event"}`)
				return
			}
			io.WriteString(w, `{"statusCode":200,"body":"pong"}`)
		})
	}
	f := setup(t, fake)
	ctx := t.Context()
	id := f.create(t, "http-api", body)
	stack := f.describe(t, id, "CREATE_COMPLETE")
	res := f.resources(t, id)
	api := gw.NewFromConfig(f.cfg)
	apiID := aws.String(res["Api"])
	apiInput := &gw.GetApiInput{ApiId: apiID}
	routeInput := &gw.GetRouteInput{ApiId: apiID, RouteId: aws.String(res["Route"])}
	integrationInput := &gw.GetIntegrationInput{ApiId: apiID, IntegrationId: aws.String(res["Integration"])}
	stageInput := &gw.GetStageInput{ApiId: apiID, StageName: aws.String(res["Stage"])}
	manualInput := &gw.GetStageInput{ApiId: apiID, StageName: aws.String(res["Manual"])}
	deploymentInput := &gw.GetDeploymentInput{ApiId: apiID, DeploymentId: aws.String(res["Deployment"])}
	jwtInput := &gw.GetAuthorizerInput{ApiId: apiID, AuthorizerId: aws.String(res["Jwt"])}
	requestInput := &gw.GetAuthorizerInput{ApiId: apiID, AuthorizerId: aws.String(res["Request"])}
	integrationResponseInput := &gw.GetIntegrationResponseInput{ApiId: apiID, IntegrationId: integrationInput.IntegrationId, IntegrationResponseId: aws.String(res["IntegrationResponse"])}
	routeResponseInput := &gw.GetRouteResponseInput{ApiId: apiID, RouteId: routeInput.RouteId, RouteResponseId: aws.String(res["RouteResponse"])}
	domainInput := &gw.GetDomainNameInput{DomainName: aws.String(res["Domain"])}
	mappingInput := &gw.GetApiMappingInput{DomainName: domainInput.DomainName, ApiMappingId: aws.String(res["Mapping"])}

	httpAPI := checked[*gw.GetApiOutput](t)(api.GetApi(ctx, apiInput))
	route := checked[*gw.GetRouteOutput](t)(api.GetRoute(ctx, routeInput))
	integration := checked[*gw.GetIntegrationOutput](t)(api.GetIntegration(ctx, integrationInput))
	stage := checked[*gw.GetStageOutput](t)(api.GetStage(ctx, stageInput))
	manual := checked[*gw.GetStageOutput](t)(api.GetStage(ctx, manualInput))
	deployment := checked[*gw.GetDeploymentOutput](t)(api.GetDeployment(ctx, deploymentInput))
	jwt := checked[*gw.GetAuthorizerOutput](t)(api.GetAuthorizer(ctx, jwtInput))
	request := checked[*gw.GetAuthorizerOutput](t)(api.GetAuthorizer(ctx, requestInput))
	integrationResponse := checked[*gw.GetIntegrationResponseOutput](t)(api.GetIntegrationResponse(ctx, integrationResponseInput))
	routeResponse := checked[*gw.GetRouteResponseOutput](t)(api.GetRouteResponse(ctx, routeResponseInput))
	domain := checked[*gw.GetDomainNameOutput](t)(api.GetDomainName(ctx, domainInput))
	mapping := checked[*gw.GetApiMappingOutput](t)(api.GetApiMapping(ctx, mappingInput))
	if aws.ToString(httpAPI.Name) != "stack-http" || httpAPI.ProtocolType != "HTTP" ||
		httpAPI.CorsConfiguration == nil || strings.Join(httpAPI.CorsConfiguration.AllowOrigins, ",") != "https://example.test" ||
		aws.ToString(route.RouteKey) != "GET /ping" || route.AuthorizationType != "JWT" || aws.ToString(route.AuthorizerId) != res["Jwt"] ||
		aws.ToString(route.Target) != "integrations/"+res["Integration"] ||
		integration.IntegrationType != "AWS_PROXY" || aws.ToString(integration.PayloadFormatVersion) != "2.0" {
		t.Fatal("API, route or integration differs from the stack")
	}
	if !aws.ToBool(stage.AutoDeploy) || aws.ToString(stage.StageName) != "$default" ||
		stage.StageVariables["Environment"] != "test" || stage.AccessLogSettings == nil ||
		aws.ToString(stage.AccessLogSettings.Format) != "$context.requestId" || stage.Tags["environment"] != "test" ||
		stage.DefaultRouteSettings == nil || !aws.ToBool(stage.DefaultRouteSettings.DetailedMetricsEnabled) ||
		aws.ToInt32(stage.RouteSettings["GET /ping"].ThrottlingBurstLimit) != 50 ||
		aws.ToString(manual.DeploymentId) != res["Deployment"] || deployment.DeploymentStatus != "DEPLOYED" {
		t.Fatal("stage or deployment differs from the stack")
	}
	if jwt.AuthorizerType != "JWT" || jwt.JwtConfiguration == nil || strings.Join(jwt.JwtConfiguration.Audience, ",") != res["Client"] ||
		aws.ToString(jwt.JwtConfiguration.Issuer) != "https://cognito-idp.us-east-1.amazonaws.com/"+res["Pool"] ||
		request.AuthorizerType != "REQUEST" || !aws.ToBool(request.EnableSimpleResponses) {
		t.Fatal("authorizers differ from the stack")
	}
	if aws.ToString(integrationResponse.IntegrationResponseKey) != "$default" || aws.ToString(routeResponse.RouteResponseKey) != "$default" ||
		aws.ToString(domain.DomainName) != "api.example.test" || len(domain.DomainNameConfigurations) != 1 ||
		aws.ToString(mapping.ApiId) != *apiID || aws.ToString(mapping.Stage) != "$default" || aws.ToString(mapping.ApiMappingKey) != "test" {
		t.Fatal("domain, mapping or response differs from the stack")
	}
	for key, want := range map[string]string{
		"ApiEndpoint": aws.ToString(httpAPI.ApiEndpoint), "DeploymentId": res["Deployment"], "MappingId": res["Mapping"],
		"IntegrationResponseId": res["IntegrationResponse"], "RouteResponseId": res["RouteResponse"],
		"RegionalDomainName":   aws.ToString(domain.DomainNameConfigurations[0].ApiGatewayDomainName),
		"RegionalHostedZoneId": aws.ToString(domain.DomainNameConfigurations[0].HostedZoneId), "DomainNameArn": aws.ToString(domain.DomainNameArn),
	} {
		if got := outputValue(t, stack, key); got == "" || got != want {
			t.Errorf("output %s = %q, want %q", key, got, want)
		}
	}

	idp := cognito.NewFromConfig(f.cfg)
	poolID, clientID := aws.String(res["Pool"]), aws.String(res["Client"])
	username, password := aws.String("operator"), aws.String("Test-password-123!")
	checked[*cognito.SignUpOutput](t)(idp.SignUp(ctx, &cognito.SignUpInput{ClientId: clientID, Username: username, Password: password}))
	checked[*cognito.AdminConfirmSignUpOutput](t)(idp.AdminConfirmSignUp(ctx, &cognito.AdminConfirmSignUpInput{UserPoolId: poolID, Username: username}))
	token := checked[*cognito.InitiateAuthOutput](t)(idp.InitiateAuth(ctx, &cognito.InitiateAuthInput{
		ClientId: clientID, AuthFlow: idptypes.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": *username, "PASSWORD": *password},
	})).AuthenticationResult.IdToken
	url := aws.ToString(f.cfg.BaseEndpoint) + "/_aws-local/execute-api/" + *apiID + "/ping"
	for _, tc := range []struct {
		token  string
		status int
	}{{"", http.StatusUnauthorized}, {aws.ToString(token), http.StatusOK}} {
		req := checked[*http.Request](t)(http.NewRequestWithContext(ctx, http.MethodGet, url, nil))
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		resp := checked[*http.Response](t)(http.DefaultClient.Do(req))
		payload, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.status || tc.status == http.StatusOK && string(payload) != "pong" {
			t.Fatalf("HTTP route returned %d %q (%v), want status %d", resp.StatusCode, payload, err, tc.status)
		}
	}

	updated := strings.NewReplacer("CorsConfiguration: {AllowOrigins: ['https://example.test'], AllowMethods: [GET]}", "Description: updated",
		"AccessLogSettings:\n        DestinationArn: arn:aws:logs:us-east-1:000000000000:log-group:http-stack\n        Format: '$context.requestId'\n      Tags: {environment: test}",
		"Tags: {release: next}", "ApiMappingKey: test", "ApiMappingKey: next").Replace(body)
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: &id, TemplateBody: &updated}))
	f.describe(t, id, "UPDATE_COMPLETE")
	httpAPI = checked[*gw.GetApiOutput](t)(api.GetApi(ctx, apiInput))
	stage = checked[*gw.GetStageOutput](t)(api.GetStage(ctx, stageInput))
	mapping = checked[*gw.GetApiMappingOutput](t)(api.GetApiMapping(ctx, mappingInput))
	if httpAPI.CorsConfiguration != nil || aws.ToString(httpAPI.Description) != "updated" || stage.AccessLogSettings != nil ||
		len(stage.Tags) != 1 || stage.Tags["release"] != "next" || aws.ToString(mapping.ApiMappingKey) != "next" {
		t.Fatal("in-place updates did not reach API Gateway")
	}

	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: &id}))
	f.describe(t, id, "DELETE_COMPLETE")
	_, err := api.GetApi(ctx, apiInput)
	requireAWSMissing(t, err)
	_, err = api.GetRoute(ctx, routeInput)
	requireAWSMissing(t, err)
	_, err = api.GetIntegration(ctx, integrationInput)
	requireAWSMissing(t, err)
	_, err = api.GetStage(ctx, stageInput)
	requireAWSMissing(t, err)
	_, err = api.GetStage(ctx, manualInput)
	requireAWSMissing(t, err)
	_, err = api.GetDeployment(ctx, deploymentInput)
	requireAWSMissing(t, err)
	_, err = api.GetAuthorizer(ctx, jwtInput)
	requireAWSMissing(t, err)
	_, err = api.GetAuthorizer(ctx, requestInput)
	requireAWSMissing(t, err)
	_, err = api.GetIntegrationResponse(ctx, integrationResponseInput)
	requireAWSMissing(t, err)
	_, err = api.GetRouteResponse(ctx, routeResponseInput)
	requireAWSMissing(t, err)
	_, err = api.GetApiMapping(ctx, mappingInput)
	requireAWSMissing(t, err)
	_, err = api.GetDomainName(ctx, domainInput)
	requireAWSMissing(t, err)
	_, err = idp.DescribeUserPoolClient(ctx, &cognito.DescribeUserPoolClientInput{UserPoolId: poolID, ClientId: clientID})
	requireAWSMissing(t, err)
	_, err = idp.DescribeUserPool(ctx, &cognito.DescribeUserPoolInput{UserPoolId: poolID})
	requireAWSMissing(t, err)
	_, err = lambda.NewFromConfig(f.cfg).GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(res["Function"])})
	requireAWSMissing(t, err)
}

func TestCloudFormationHTTPAPIDefinitions(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	storage := s3.NewFromConfig(f.cfg, func(o *s3.Options) { o.UsePathStyle = true })
	bucket, key := aws.String("cfn-http-openapi"), aws.String("openapi.json")
	checked[*s3.CreateBucketOutput](t)(storage.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	const spec = `{"openapi":"3.0.1","info":{"title":"s3-import","version":"1"},"paths":{"/s3":{"get":{"responses":{"200":{"description":"OK"}},"x-amazon-apigateway-integration":{"type":"http_proxy","httpMethod":"GET","uri":"http://127.0.0.1:1","payloadFormatVersion":"1.0"}}}}}`
	obj := checked[*s3.PutObjectOutput](t)(storage.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key, Body: strings.NewReader(spec)}))
	body := strings.ReplaceAll(`
Resources:
  S3:
    Type: AWS::ApiGatewayV2::Api
    Properties:
      BodyS3Location: {Bucket: cfn-http-openapi, Key: openapi.json, Etag: 'OBJECT_ETAG'}
      FailOnWarnings: true
  Inline:
    Type: AWS::ApiGatewayV2::Api
    Properties:
      Body:
        openapi: '3.0.1'
        info: {title: inline-import, version: '1'}
        paths: {}
      Tags: {source: inline}
  Quick:
    Type: AWS::ApiGatewayV2::Api
    Properties:
      Name: quick-create
      ProtocolType: HTTP
      Target: 'http://127.0.0.1:1'
      RouteKey: GET /quick
`, "OBJECT_ETAG", strings.Trim(aws.ToString(obj.ETag), `"`))
	id := f.create(t, "http-definitions", body)
	f.describe(t, id, "CREATE_COMPLETE")
	res := f.resources(t, id)
	api := gw.NewFromConfig(f.cfg)
	for logical, want := range map[string]string{"S3": "GET /s3", "Quick": "GET /quick"} {
		items := checked[*gw.GetRoutesOutput](t)(api.GetRoutes(ctx, &gw.GetRoutesInput{ApiId: aws.String(res[logical])})).Items
		if len(items) != 1 || aws.ToString(items[0].RouteKey) != want {
			t.Fatalf("%s routes = %v, want %s", logical, items, want)
		}
	}
	quickStage := checked[*gw.GetStageOutput](t)(api.GetStage(ctx, &gw.GetStageInput{ApiId: aws.String(res["Quick"]), StageName: aws.String("$default")}))
	if !aws.ToBool(quickStage.AutoDeploy) {
		t.Fatal("quick create did not create an auto-deploy stage")
	}
	inline := &gw.GetApiInput{ApiId: aws.String(res["Inline"])}
	out := checked[*gw.GetApiOutput](t)(api.GetApi(ctx, inline))
	if aws.ToString(out.Name) != "inline-import" || out.Tags["source"] != "inline" {
		t.Fatalf("inline import differs from the template: %v", out)
	}
	updated := strings.ReplaceAll(body, "inline-import", "reimported")
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: &id, TemplateBody: &updated}))
	f.describe(t, id, "UPDATE_COMPLETE")
	out = checked[*gw.GetApiOutput](t)(api.GetApi(ctx, inline))
	if aws.ToString(out.Name) != "reimported" || out.Tags["source"] != "inline" {
		t.Fatalf("reimport differs from the template: %v", out)
	}
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: &id}))
	f.describe(t, id, "DELETE_COMPLETE")
	for _, physicalID := range res {
		_, err := api.GetApi(ctx, &gw.GetApiInput{ApiId: aws.String(physicalID)})
		requireAWSMissing(t, err)
	}
}
