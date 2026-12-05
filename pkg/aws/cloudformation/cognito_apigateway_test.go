package cloudformation_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigateway"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentity"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	idptypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

func TestCognitoAndAPIGatewayStack(t *testing.T) {
	const body = `
Resources:
  Pool:
    Type: AWS::Cognito::UserPool
    Properties: {UserPoolName: stack-pool}
  Client:
    Type: AWS::Cognito::UserPoolClient
    Properties:
      UserPoolId: !Ref Pool
      ClientName: stack-client
      GenerateSecret: false
      ExplicitAuthFlows: [ALLOW_USER_PASSWORD_AUTH, ALLOW_REFRESH_TOKEN_AUTH]
  Group:
    Type: AWS::Cognito::UserPoolGroup
    Properties: {UserPoolId: !Ref Pool, GroupName: operators}
  Domain:
    Type: AWS::Cognito::UserPoolDomain
    Properties: {UserPoolId: !Ref Pool, Domain: stack-pool}
  Server:
    Type: AWS::Cognito::UserPoolResourceServer
    Properties:
      UserPoolId: !Ref Pool
      Identifier: inventory
      Name: Inventory
      Scopes: [{ScopeName: read, ScopeDescription: Read inventory}]
  Identity:
    Type: AWS::Cognito::IdentityPool
    Properties:
      IdentityPoolName: stack-identity
      AllowUnauthenticatedIdentities: false
      CognitoIdentityProviders:
        - {ProviderName: !GetAtt Pool.ProviderName, ClientId: !Ref Client}
  Roles:
    Type: AWS::Cognito::IdentityPoolRoleAttachment
    Properties:
      IdentityPoolId: !Ref Identity
      Roles: {authenticated: 'arn:aws:iam::000000000000:role/stack-role'}
  Api:
    Type: AWS::ApiGateway::RestApi
    Properties: {Name: stack-api}
  Path:
    Type: AWS::ApiGateway::Resource
    Properties: {RestApiId: !Ref Api, ParentId: !GetAtt Api.RootResourceId, PathPart: ping}
  Auth:
    Type: AWS::ApiGateway::Authorizer
    Properties: {RestApiId: !Ref Api, Name: pool-auth, Type: COGNITO_USER_POOLS, ProviderARNs: [!GetAtt Pool.Arn]}
  Model:
    Type: AWS::ApiGateway::Model
    Properties: {RestApiId: !Ref Api, Name: Ping, ContentType: application/json, Schema: {type: object}}
  Validator:
    Type: AWS::ApiGateway::RequestValidator
    Properties: {RestApiId: !Ref Api, Name: ping-validator, ValidateRequestParameters: true}
  GatewayResponse:
    Type: AWS::ApiGateway::GatewayResponse
    Properties: {RestApiId: !Ref Api, ResponseType: DEFAULT_4XX, StatusCode: '400'}
  Method:
    Type: AWS::ApiGateway::Method
    Properties:
      RestApiId: !Ref Api
      ResourceId: !Ref Path
      HttpMethod: GET
      AuthorizationType: COGNITO_USER_POOLS
      AuthorizerId: !Ref Auth
      RequestValidatorId: !Ref Validator
      MethodResponses:
        - StatusCode: '200'
          ResponseModels: {application/json: !Ref Model}
          ResponseParameters: {method.response.header.X-Mock: true}
      Integration:
        Type: MOCK
        RequestTemplates: {application/json: '{"statusCode":200}'}
        IntegrationResponses:
          - StatusCode: '200'
            ResponseTemplates: {application/json: '{"pong":true}'}
            ResponseParameters: {method.response.header.X-Mock: "'yes'"}
  Deployment:
    Type: AWS::ApiGateway::Deployment
    DependsOn: Method
    Properties:
      RestApiId: !Ref Api
      StageName: implicit
      StageDescription: {Description: created with deployment}
  Stage:
    Type: AWS::ApiGateway::Stage
    Properties:
      RestApiId: !Ref Api
      DeploymentId: !Ref Deployment
      StageName: live
      MethodSettings: [{ResourcePath: '/*', HttpMethod: '*', MetricsEnabled: true}]
  Key:
    Type: AWS::ApiGateway::ApiKey
    Properties: {Name: stack-key, Enabled: true}
  Plan:
    Type: AWS::ApiGateway::UsagePlan
    Properties:
      UsagePlanName: stack-plan
      ApiStages:
        - ApiId: !Ref Api
          Stage: !Ref Stage
          Throttle: {'/ping/GET': {BurstLimit: 2, RateLimit: 1}}
  PlanKey:
    Type: AWS::ApiGateway::UsagePlanKey
    Properties: {KeyId: !Ref Key, KeyType: API_KEY, UsagePlanId: !Ref Plan}
Outputs:
  PoolArn: {Value: !GetAtt Pool.Arn}
  PoolId: {Value: !GetAtt Pool.UserPoolId}
  ProviderName: {Value: !GetAtt Pool.ProviderName}
  ProviderURL: {Value: !GetAtt Pool.ProviderURL}
  ClientId: {Value: !GetAtt Client.ClientId}
  ClientName: {Value: !GetAtt Client.Name}
  ClientSecret: {Value: !GetAtt Client.ClientSecret}
  DomainTarget: {Value: !GetAtt Domain.CloudFrontDistribution}
  IdentityName: {Value: !GetAtt Identity.Name}
  IdentityId: {Value: !GetAtt Identity.Id}
  AttachmentId: {Value: !GetAtt Roles.Id}
  ApiId: {Value: !GetAtt Api.RestApiId}
  Root: {Value: !GetAtt Api.RootResourceId}
  PathId: {Value: !GetAtt Path.ResourceId}
  AuthorizerId: {Value: !GetAtt Auth.AuthorizerId}
  DeploymentId: {Value: !GetAtt Deployment.DeploymentId}
  KeyId: {Value: !GetAtt Key.APIKeyId}
  PlanId: {Value: !GetAtt Plan.Id}
  PlanKeyId: {Value: !GetAtt PlanKey.Id}
  ValidatorId: {Value: !GetAtt Validator.RequestValidatorId}
  GatewayResponseId: {Value: !GetAtt GatewayResponse.Id}
`
	f := setup(t, nil)
	ctx := t.Context()
	name := aws.String("cognito-api")
	id := f.create(t, *name, body)
	stack := f.describe(t, *name, "CREATE_COMPLETE")
	res := f.resources(t, *name)
	outputs := map[string]string{}
	for _, out := range stack.Outputs {
		outputs[aws.ToString(out.OutputKey)] = aws.ToString(out.OutputValue)
	}
	idp := cognitoidentityprovider.NewFromConfig(f.cfg)
	identity := cognitoidentity.NewFromConfig(f.cfg)
	api := apigateway.NewFromConfig(f.cfg)
	poolID, clientID, identityID := aws.String(res["Pool"]), aws.String(res["Client"]), aws.String(res["Identity"])
	apiID, resourceID, deploymentID := aws.String(res["Api"]), aws.String(res["Path"]), aws.String(res["Deployment"])
	pool := checked[*cognitoidentityprovider.DescribeUserPoolOutput](t)(idp.DescribeUserPool(ctx, &cognitoidentityprovider.DescribeUserPoolInput{UserPoolId: poolID})).UserPool
	clientInput := &cognitoidentityprovider.DescribeUserPoolClientInput{UserPoolId: poolID, ClientId: clientID}
	client := checked[*cognitoidentityprovider.DescribeUserPoolClientOutput](t)(idp.DescribeUserPoolClient(ctx, clientInput)).UserPoolClient
	groupInput := &cognitoidentityprovider.GetGroupInput{UserPoolId: poolID, GroupName: aws.String(res["Group"])}
	group := checked[*cognitoidentityprovider.GetGroupOutput](t)(idp.GetGroup(ctx, groupInput)).Group
	domainInput := &cognitoidentityprovider.DescribeUserPoolDomainInput{Domain: aws.String(res["Domain"])}
	domain := checked[*cognitoidentityprovider.DescribeUserPoolDomainOutput](t)(idp.DescribeUserPoolDomain(ctx, domainInput)).DomainDescription
	serverInput := &cognitoidentityprovider.DescribeResourceServerInput{UserPoolId: poolID, Identifier: aws.String(res["Server"])}
	server := checked[*cognitoidentityprovider.DescribeResourceServerOutput](t)(idp.DescribeResourceServer(ctx, serverInput)).ResourceServer
	identityInput := &cognitoidentity.DescribeIdentityPoolInput{IdentityPoolId: identityID}
	identityPool := checked[*cognitoidentity.DescribeIdentityPoolOutput](t)(identity.DescribeIdentityPool(ctx, identityInput))
	rolesInput := &cognitoidentity.GetIdentityPoolRolesInput{IdentityPoolId: identityID}
	roles := checked[*cognitoidentity.GetIdentityPoolRolesOutput](t)(identity.GetIdentityPoolRoles(ctx, rolesInput))
	if aws.ToString(pool.Name) != "stack-pool" || aws.ToString(client.ClientName) != "stack-client" || aws.ToString(group.GroupName) != "operators" ||
		aws.ToString(domain.UserPoolId) != *poolID || len(server.Scopes) != 1 || len(identityPool.CognitoIdentityProviders) != 1 ||
		aws.ToString(identityPool.CognitoIdentityProviders[0].ClientId) != *clientID || roles.Roles["authenticated"] != "arn:aws:iam::000000000000:role/stack-role" {
		t.Fatal("Cognito resources do not match the stack")
	}
	provider := "cognito-idp.us-east-1.amazonaws.com/" + *poolID

	apiInput := &apigateway.GetRestApiInput{RestApiId: apiID}
	rest := checked[*apigateway.GetRestApiOutput](t)(api.GetRestApi(ctx, apiInput))
	resourceInput := &apigateway.GetResourceInput{RestApiId: apiID, ResourceId: resourceID}
	path := checked[*apigateway.GetResourceOutput](t)(api.GetResource(ctx, resourceInput))
	methodInput := &apigateway.GetMethodInput{RestApiId: apiID, ResourceId: resourceID, HttpMethod: aws.String("GET")}
	method := checked[*apigateway.GetMethodOutput](t)(api.GetMethod(ctx, methodInput))
	authInput := &apigateway.GetAuthorizerInput{RestApiId: apiID, AuthorizerId: aws.String(res["Auth"])}
	auth := checked[*apigateway.GetAuthorizerOutput](t)(api.GetAuthorizer(ctx, authInput))
	deploymentInput := &apigateway.GetDeploymentInput{RestApiId: apiID, DeploymentId: deploymentID}
	deployment := checked[*apigateway.GetDeploymentOutput](t)(api.GetDeployment(ctx, deploymentInput))
	stageInput := &apigateway.GetStageInput{RestApiId: apiID, StageName: aws.String(res["Stage"])}
	stage := checked[*apigateway.GetStageOutput](t)(api.GetStage(ctx, stageInput))
	implicitInput := &apigateway.GetStageInput{RestApiId: apiID, StageName: aws.String("implicit")}
	implicit := checked[*apigateway.GetStageOutput](t)(api.GetStage(ctx, implicitInput))
	root := checked[*apigateway.GetResourceOutput](t)(api.GetResource(ctx, &apigateway.GetResourceInput{RestApiId: apiID, ResourceId: aws.String(outputs["Root"])}))
	keyInput := &apigateway.GetApiKeyInput{ApiKey: aws.String(res["Key"])}
	key := checked[*apigateway.GetApiKeyOutput](t)(api.GetApiKey(ctx, keyInput))
	planInput := &apigateway.GetUsagePlanInput{UsagePlanId: aws.String(res["Plan"])}
	plan := checked[*apigateway.GetUsagePlanOutput](t)(api.GetUsagePlan(ctx, planInput))
	planKeyInput := &apigateway.GetUsagePlanKeyInput{UsagePlanId: planInput.UsagePlanId, KeyId: keyInput.ApiKey}
	planKey := checked[*apigateway.GetUsagePlanKeyOutput](t)(api.GetUsagePlanKey(ctx, planKeyInput))
	modelInput := &apigateway.GetModelInput{RestApiId: apiID, ModelName: aws.String(res["Model"])}
	model := checked[*apigateway.GetModelOutput](t)(api.GetModel(ctx, modelInput))
	validatorInput := &apigateway.GetRequestValidatorInput{RestApiId: apiID, RequestValidatorId: aws.String(res["Validator"])}
	validator := checked[*apigateway.GetRequestValidatorOutput](t)(api.GetRequestValidator(ctx, validatorInput))
	responseInput := &apigateway.GetGatewayResponseInput{RestApiId: apiID, ResponseType: "DEFAULT_4XX"}
	response := checked[*apigateway.GetGatewayResponseOutput](t)(api.GetGatewayResponse(ctx, responseInput))
	if aws.ToString(rest.Name) != "stack-api" || aws.ToString(root.Path) != "/" || aws.ToString(path.Path) != "/ping" ||
		aws.ToString(method.AuthorizerId) != res["Auth"] || method.MethodIntegration == nil || method.MethodIntegration.Type != "MOCK" ||
		method.MethodIntegration.IntegrationResponses["200"].ResponseTemplates["application/json"] != `{"pong":true}` ||
		method.MethodResponses["200"].ResponseModels["application/json"] != "Ping" ||
		len(auth.ProviderARNs) != 1 || auth.ProviderARNs[0] != aws.ToString(pool.Arn) ||
		aws.ToString(stage.DeploymentId) != *deploymentID || !stage.MethodSettings["*/*"].MetricsEnabled || aws.ToString(implicit.Description) != "created with deployment" ||
		aws.ToString(implicit.DeploymentId) != *deploymentID || !key.Enabled || len(plan.ApiStages) != 1 ||
		aws.ToString(plan.ApiStages[0].Stage) != "live" || aws.ToString(planKey.Id) != res["Key"] || aws.ToString(model.Name) != "Ping" ||
		!validator.ValidateRequestParameters || aws.ToString(response.StatusCode) != "400" {
		t.Fatal("API Gateway resources do not match the stack")
	}
	wantOutputs := map[string]string{
		"PoolArn": aws.ToString(pool.Arn), "PoolId": *poolID, "ProviderName": provider, "ProviderURL": "https://" + provider,
		"ClientId": *clientID, "ClientName": "stack-client", "ClientSecret": "", "DomainTarget": aws.ToString(domain.CloudFrontDistribution),
		"IdentityName": "stack-identity", "IdentityId": *identityID, "AttachmentId": *identityID, "ApiId": *apiID,
		"Root": aws.ToString(path.ParentId), "PathId": *resourceID, "AuthorizerId": aws.ToString(auth.Id), "DeploymentId": aws.ToString(deployment.Id),
		"KeyId": aws.ToString(key.Id), "PlanId": aws.ToString(plan.Id), "PlanKeyId": aws.ToString(planKey.Id), "ValidatorId": aws.ToString(validator.Id),
		"GatewayResponseId": *apiID + ":DEFAULT_4XX",
	}
	for k, want := range wantOutputs {
		if got, ok := outputs[k]; !ok || got != want {
			t.Errorf("output %s = %q, want %q (present %t)", k, got, want, ok)
		}
	}
	if res["Roles"] != *identityID || res["PlanKey"] != res["Key"]+":"+res["Plan"] {
		t.Fatalf("unexpected attachment or usage plan key Ref: %v", res)
	}

	username, password := aws.String("operator"), aws.String("Test-password-123!")
	checked[*cognitoidentityprovider.SignUpOutput](t)(idp.SignUp(ctx, &cognitoidentityprovider.SignUpInput{ClientId: clientID, Username: username, Password: password}))
	checked[*cognitoidentityprovider.AdminConfirmSignUpOutput](t)(idp.AdminConfirmSignUp(ctx, &cognitoidentityprovider.AdminConfirmSignUpInput{UserPoolId: poolID, Username: username}))
	token := checked[*cognitoidentityprovider.InitiateAuthOutput](t)(idp.InitiateAuth(ctx, &cognitoidentityprovider.InitiateAuthInput{
		ClientId: clientID, AuthFlow: idptypes.AuthFlowTypeUserPasswordAuth, AuthParameters: map[string]string{"USERNAME": *username, "PASSWORD": *password},
	})).AuthenticationResult.IdToken
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, aws.ToString(f.cfg.BaseEndpoint)+"/_aws-local/execute-api/"+*apiID+"/live/ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", aws.ToString(token))
	httpResponse := checked[*http.Response](t)(http.DefaultClient.Do(req))
	defer httpResponse.Body.Close()
	payload := checked[[]byte](t)(io.ReadAll(httpResponse.Body))
	if httpResponse.StatusCode != http.StatusOK || string(payload) != `{"pong":true}` || httpResponse.Header.Get("X-Mock") != "yes" {
		t.Fatalf("MOCK response = %d %s %v", httpResponse.StatusCode, payload, httpResponse.Header)
	}

	updated := strings.NewReplacer("GenerateSecret: false", "GenerateSecret: true", "BurstLimit: 2", "BurstLimit: 3",
		"MetricsEnabled: true", "MetricsEnabled: false", "UserPoolName: stack-pool", "UserPoolName: renamed-pool", "'{\"pong\":true}'", "'{\"pong\":false}'",
		"Domain: stack-pool}", "Domain: stack-pool, ManagedLoginVersion: 2}").Replace(body)
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: name, TemplateBody: &updated}))
	stack = f.describe(t, *name, "UPDATE_COMPLETE")
	next := f.resources(t, *name)
	for logical, physical := range res {
		if logical == "Client" && next[logical] == physical || logical != "Client" && next[logical] != physical {
			t.Errorf("unexpected update of %s from %q to %q", logical, physical, next[logical])
		}
	}
	_, err = idp.DescribeUserPoolClient(ctx, clientInput)
	requireAWSMissing(t, err)
	clientInput.ClientId = aws.String(next["Client"])
	newClient := checked[*cognitoidentityprovider.DescribeUserPoolClientOutput](t)(idp.DescribeUserPoolClient(ctx, clientInput)).UserPoolClient
	updatedOutputs := map[string]string{}
	for _, out := range stack.Outputs {
		updatedOutputs[aws.ToString(out.OutputKey)] = aws.ToString(out.OutputValue)
	}
	if secret := aws.ToString(newClient.ClientSecret); secret == "" || updatedOutputs["ClientSecret"] != secret || updatedOutputs["ClientId"] != next["Client"] {
		t.Fatal("replacement client or its stack outputs are missing")
	}
	identityPool = checked[*cognitoidentity.DescribeIdentityPoolOutput](t)(identity.DescribeIdentityPool(ctx, identityInput))
	plan = checked[*apigateway.GetUsagePlanOutput](t)(api.GetUsagePlan(ctx, planInput))
	method = checked[*apigateway.GetMethodOutput](t)(api.GetMethod(ctx, methodInput))
	domain = checked[*cognitoidentityprovider.DescribeUserPoolDomainOutput](t)(idp.DescribeUserPoolDomain(ctx, domainInput)).DomainDescription
	stage = checked[*apigateway.GetStageOutput](t)(api.GetStage(ctx, stageInput))
	pool = checked[*cognitoidentityprovider.DescribeUserPoolOutput](t)(idp.DescribeUserPool(ctx, &cognitoidentityprovider.DescribeUserPoolInput{UserPoolId: poolID})).UserPool
	if aws.ToString(pool.Name) != "renamed-pool" ||
		aws.ToString(identityPool.CognitoIdentityProviders[0].ClientId) != next["Client"] ||
		plan.ApiStages[0].Throttle["/ping/GET"].BurstLimit != 3 ||
		method.MethodIntegration.IntegrationResponses["200"].ResponseTemplates["application/json"] != `{"pong":false}` ||
		aws.ToInt32(domain.ManagedLoginVersion) != 2 || stage.MethodSettings["*/*"].MetricsEnabled {
		t.Fatal("in-place updates did not reach the services")
	}

	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: name}))
	f.describe(t, id, "DELETE_COMPLETE")
	_, err = idp.DescribeUserPool(ctx, &cognitoidentityprovider.DescribeUserPoolInput{UserPoolId: poolID})
	requireAWSMissing(t, err)
	_, err = idp.DescribeUserPoolClient(ctx, clientInput)
	requireAWSMissing(t, err)
	_, err = idp.GetGroup(ctx, groupInput)
	requireAWSMissing(t, err)
	_, err = idp.DescribeResourceServer(ctx, serverInput)
	requireAWSMissing(t, err)
	deletedDomain := checked[*cognitoidentityprovider.DescribeUserPoolDomainOutput](t)(idp.DescribeUserPoolDomain(ctx, domainInput)).DomainDescription
	if deletedDomain != nil && aws.ToString(deletedDomain.Domain) != "" {
		t.Fatal("domain survived stack deletion")
	}
	_, err = identity.DescribeIdentityPool(ctx, identityInput)
	requireAWSMissing(t, err)
	_, err = identity.GetIdentityPoolRoles(ctx, rolesInput)
	requireAWSMissing(t, err)
	_, err = api.GetRestApi(ctx, apiInput)
	requireAWSMissing(t, err)
	_, err = api.GetResource(ctx, resourceInput)
	requireAWSMissing(t, err)
	_, err = api.GetMethod(ctx, methodInput)
	requireAWSMissing(t, err)
	_, err = api.GetAuthorizer(ctx, authInput)
	requireAWSMissing(t, err)
	_, err = api.GetDeployment(ctx, deploymentInput)
	requireAWSMissing(t, err)
	_, err = api.GetStage(ctx, stageInput)
	requireAWSMissing(t, err)
	_, err = api.GetStage(ctx, implicitInput)
	requireAWSMissing(t, err)
	_, err = api.GetModel(ctx, modelInput)
	requireAWSMissing(t, err)
	_, err = api.GetRequestValidator(ctx, validatorInput)
	requireAWSMissing(t, err)
	_, err = api.GetGatewayResponse(ctx, responseInput)
	requireAWSMissing(t, err)
	_, err = api.GetApiKey(ctx, keyInput)
	requireAWSMissing(t, err)
	_, err = api.GetUsagePlan(ctx, planInput)
	requireAWSMissing(t, err)
	_, err = api.GetUsagePlanKey(ctx, planKeyInput)
	requireAWSMissing(t, err)
}

func requireAWSMissing(t *testing.T, err error) {
	t.Helper()
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || (apiErr.ErrorCode() != "ResourceNotFoundException" && apiErr.ErrorCode() != "NotFoundException") {
		t.Errorf("expected service not-found error, got %v", err)
	}
}

func TestRestAPICloudFormationImports(t *testing.T) {
	f := setup(t, nil)
	ctx := t.Context()
	storage := s3.NewFromConfig(f.cfg, func(o *s3.Options) { o.UsePathStyle = true })
	bucket, key := aws.String("cfn-openapi"), aws.String("api.json")
	checked[*s3.CreateBucketOutput](t)(storage.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}))
	const spec = `{"openapi":"3.0.1","info":{"title":"s3-import","version":"1"},"paths":{"/from-s3":{"get":{"responses":{"200":{"description":"OK"}},"x-amazon-apigateway-integration":{"type":"mock","responses":{"default":{"statusCode":"200"}}}}}}}`
	object := checked[*s3.PutObjectOutput](t)(storage.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: key, Body: strings.NewReader(spec)}))
	const body = `
Resources:
  Inline:
    Type: AWS::ApiGateway::RestApi
    Properties:
      Name: inline-override
      Body:
        openapi: '3.0.1'
        info: {title: inline-import, version: '1'}
        paths: {/inline: {get: {responses: {'200': {description: OK}}}}}
      Tags: [{Key: Owner, Value: tests}]
  S3:
    Type: AWS::ApiGateway::RestApi
    Properties:
      BodyS3Location: {Bucket: cfn-openapi, Key: api.json, ETag: 'OBJECT_ETAG'}
`
	name := aws.String("api-import")
	template := strings.ReplaceAll(body, "OBJECT_ETAG", aws.ToString(object.ETag))
	id := f.create(t, *name, template)
	f.describe(t, *name, "CREATE_COMPLETE")
	res := f.resources(t, *name)
	api := apigateway.NewFromConfig(f.cfg)
	check := func(logical, name, path string) {
		t.Helper()
		apiID := aws.String(res[logical])
		got := checked[*apigateway.GetRestApiOutput](t)(api.GetRestApi(ctx, &apigateway.GetRestApiInput{RestApiId: apiID}))
		list := checked[*apigateway.GetResourcesOutput](t)(api.GetResources(ctx, &apigateway.GetResourcesInput{RestApiId: apiID}))
		if aws.ToString(got.Name) != name || logical == "Inline" && got.Tags["Owner"] != "tests" {
			t.Errorf("imported %s API = %+v", logical, got)
		}
		for _, item := range list.Items {
			if aws.ToString(item.Path) == path {
				return
			}
		}
		t.Errorf("imported %s API is missing %s", logical, path)
	}
	check("Inline", "inline-override", "/inline")
	check("S3", "s3-import", "/from-s3")
	badETag := strings.ReplaceAll(body, "OBJECT_ETAG", "invalid")
	f.create(t, "bad-api-import", badETag)
	rollback := f.describe(t, "bad-api-import", "ROLLBACK_COMPLETE")
	if !strings.Contains(aws.ToString(rollback.StackStatusReason), "does not match ETag") {
		t.Errorf("invalid ETag rollback reason = %q", aws.ToString(rollback.StackStatusReason))
	}
	updated := strings.ReplaceAll(template, "/inline:", "/updated:")
	checked[*cfn.UpdateStackOutput](t)(f.client.UpdateStack(ctx, &cfn.UpdateStackInput{StackName: name, TemplateBody: &updated}))
	f.describe(t, *name, "UPDATE_COMPLETE")
	check("Inline", "inline-override", "/updated")
	checked[*cfn.DeleteStackOutput](t)(f.client.DeleteStack(ctx, &cfn.DeleteStackInput{StackName: name}))
	f.describe(t, id, "DELETE_COMPLETE")
}
