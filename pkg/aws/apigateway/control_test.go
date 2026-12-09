package apigateway_test

import (
	"encoding/json"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	apigw "github.com/aws/aws-sdk-go-v2/service/apigateway"
	"github.com/aws/aws-sdk-go-v2/service/apigateway/types"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func TestRestApiLifecycle(t *testing.T) {
	e := start(t)
	c := e.c
	ctx := e.ctx()
	out, err := c.CreateRestApi(ctx, &apigw.CreateRestApiInput{
		Name: aws.String("lifecycle"), Description: aws.String("d"), BinaryMediaTypes: []string{"image/png"}, ApiKeySource: types.ApiKeySourceTypeAuthorizer,
		EndpointConfiguration: &types.EndpointConfiguration{Types: []types.EndpointType{types.EndpointTypeRegional}},
		Policy:                aws.String(`{"Version":"2012-10-17","Statement":[]}`), Tags: map[string]string{"team": "a"}, MinimumCompressionSize: aws.Int32(1024),
	})
	e.must(err)
	id := aws.ToString(out.Id)
	if len(id) != 10 || strings.ToLower(id) != id || aws.ToString(out.RootResourceId) == "" || len(aws.ToString(out.RootResourceId)) != 10 {
		t.Errorf("ids = %q %q", id, aws.ToString(out.RootResourceId))
	}
	got, err := c.GetRestApi(ctx, &apigw.GetRestApiInput{RestApiId: &id})
	e.must(err)
	if got.ApiKeySource != types.ApiKeySourceTypeAuthorizer || got.EndpointConfiguration.Types[0] != types.EndpointTypeRegional ||
		got.BinaryMediaTypes[0] != "image/png" || got.Tags["team"] != "a" || aws.ToInt32(got.MinimumCompressionSize) != 1024 || got.Policy == nil || got.CreatedDate == nil {
		t.Errorf("GetRestApi = %+v", got)
	}
	// Defaults: EDGE, HEADER.
	plain, err := c.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("plain")})
	e.must(err)
	if plain.ApiKeySource != types.ApiKeySourceTypeHeader || plain.EndpointConfiguration.Types[0] != types.EndpointTypeEdge {
		t.Errorf("defaults = %v %v", plain.ApiKeySource, plain.EndpointConfiguration)
	}

	_, err = c.UpdateRestApi(ctx, &apigw.UpdateRestApiInput{RestApiId: &id, PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/name"), Value: aws.String("renamed")},
		{Op: types.OpAdd, Path: aws.String("/binaryMediaTypes/application~1pdf")},
		{Op: types.OpRemove, Path: aws.String("/binaryMediaTypes/image~1png")},
		{Op: types.OpReplace, Path: aws.String("/minimumCompressionSize"), Value: aws.String("2048")},
		{Op: types.OpReplace, Path: aws.String("/disableExecuteApiEndpoint"), Value: aws.String("true")},
		{Op: types.OpReplace, Path: aws.String("/endpointConfiguration/types"), Value: aws.String("PRIVATE")},
	}})
	e.must(err)
	got, err = c.GetRestApi(ctx, &apigw.GetRestApiInput{RestApiId: &id})
	e.must(err)
	if aws.ToString(got.Name) != "renamed" || len(got.BinaryMediaTypes) != 1 || got.BinaryMediaTypes[0] != "application/pdf" ||
		aws.ToInt32(got.MinimumCompressionSize) != 2048 || !got.DisableExecuteApiEndpoint || got.EndpointConfiguration.Types[0] != types.EndpointTypePrivate {
		t.Errorf("after UpdateRestApi = %+v", got)
	}
	_, err = c.UpdateRestApi(ctx, &apigw.UpdateRestApiInput{RestApiId: &id, PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/nope"), Value: aws.String("x")}}})
	if code(err) != "BadRequestException" {
		t.Errorf("a patch of an unknown member: %v", err)
	}

	list, err := c.GetRestApis(ctx, &apigw.GetRestApisInput{Limit: aws.Int32(1)})
	e.must(err)
	if len(list.Items) != 1 || list.Position == nil {
		t.Fatalf("page one = %d items, position %v", len(list.Items), list.Position)
	}
	rest, err := c.GetRestApis(ctx, &apigw.GetRestApisInput{Position: list.Position})
	e.must(err)
	if len(rest.Items) != 1 || rest.Position != nil {
		t.Errorf("page two = %d items, position %v", len(rest.Items), rest.Position)
	}

	_, err = c.GetRestApi(ctx, &apigw.GetRestApiInput{RestApiId: aws.String("nope123456")})
	if code(err) != "NotFoundException" || !strings.Contains(err.Error(), "Invalid REST API identifier specified 000000000000:nope123456") {
		t.Errorf("missing API: %v", err)
	}
	_, err = c.CreateRestApi(ctx, &apigw.CreateRestApiInput{Name: aws.String("")})
	if code(err) != "BadRequestException" {
		t.Errorf("no name: %v", err)
	}
	_, err = c.DeleteRestApi(ctx, &apigw.DeleteRestApiInput{RestApiId: &id})
	e.must(err)
	_, err = c.GetRestApi(ctx, &apigw.GetRestApiInput{RestApiId: &id})
	if code(err) != "NotFoundException" {
		t.Errorf("after delete: %v", err)
	}
}

func TestResourcesMethodsAndIntegrations(t *testing.T) {
	e := start(t)
	c := e.c
	ctx := e.ctx()
	api, root := e.newAPI("tree")
	pets := e.resource(api, root, "pets")
	pet := e.resource(api, pets, "{petId}")
	proxy := e.resource(api, root, "{proxy+}")

	res, err := c.GetResources(ctx, &apigw.GetResourcesInput{RestApiId: &api})
	e.must(err)
	var paths []string
	for _, r := range res.Items {
		paths = append(paths, aws.ToString(r.Path))
	}
	if strings.Join(paths, " ") != "/ /pets /pets/{petId} /{proxy+}" {
		t.Errorf("paths = %v", paths)
	}
	_, err = c.CreateResource(ctx, &apigw.CreateResourceInput{RestApiId: &api, ParentId: &root, PathPart: aws.String("pets")})
	if code(err) != "ConflictException" {
		t.Errorf("duplicate path part: %v", err)
	}
	_, err = c.CreateResource(ctx, &apigw.CreateResourceInput{RestApiId: &api, ParentId: &pets, PathPart: aws.String("{other}")})
	if code(err) != "ConflictException" {
		t.Errorf("a second variable sibling: %v", err)
	}
	_, err = c.CreateResource(ctx, &apigw.CreateResourceInput{RestApiId: &api, ParentId: &proxy, PathPart: aws.String("x")})
	if code(err) != "BadRequestException" {
		t.Errorf("a child of a greedy path: %v", err)
	}
	_, err = c.CreateResource(ctx, &apigw.CreateResourceInput{RestApiId: &api, ParentId: &root, PathPart: aws.String("bad part")})
	if code(err) != "BadRequestException" {
		t.Errorf("a bad path part: %v", err)
	}

	// Methods, with their parameters, responses and integration, embedded.
	e.route(api, pet, "GET", &apigw.PutMethodInput{RequestParameters: map[string]bool{"method.request.path.petId": true}, OperationName: aws.String("getPet"), ApiKeyRequired: true},
		&apigw.PutIntegrationInput{Type: types.IntegrationTypeHttp, IntegrationHttpMethod: aws.String("GET"), Uri: aws.String("http://pets.internal/{petId}"),
			RequestParameters: map[string]string{"integration.request.path.petId": "method.request.path.petId"}, TimeoutInMillis: aws.Int32(5000)})
	e.integrationResponse(api, pet, "GET", "200", "", map[string]string{"method.response.header.X-A": "'a'"}, map[string]string{"application/json": "$input.body"})
	m, err := c.GetMethod(ctx, &apigw.GetMethodInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("GET")})
	e.must(err)
	if aws.ToString(m.OperationName) != "getPet" || !aws.ToBool(m.ApiKeyRequired) || aws.ToString(m.AuthorizationType) != "NONE" || !m.RequestParameters["method.request.path.petId"] ||
		m.MethodIntegration == nil || m.MethodIntegration.TimeoutInMillis != 5000 || aws.ToString(m.MethodIntegration.HttpMethod) != "GET" ||
		m.MethodIntegration.PassthroughBehavior == nil || *m.MethodIntegration.PassthroughBehavior != "WHEN_NO_MATCH" || aws.ToString(m.MethodIntegration.CacheNamespace) != pet ||
		m.MethodIntegration.IntegrationResponses["200"].ResponseTemplates["application/json"] != "$input.body" || m.MethodResponses["200"].ResponseParameters["method.response.header.X-A"] {
		t.Errorf("GetMethod = %+v\nintegration = %+v", m, m.MethodIntegration)
	}
	embedded, err := c.GetResources(ctx, &apigw.GetResourcesInput{RestApiId: &api, Embed: []string{"methods"}})
	e.must(err)
	for _, r := range embedded.Items {
		if aws.ToString(r.Id) == pet && r.ResourceMethods["GET"].MethodIntegration == nil {
			t.Errorf("embed=methods lacks the integration: %+v", r.ResourceMethods)
		}
	}
	_, err = c.PutMethod(ctx, &apigw.PutMethodInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("GET"), AuthorizationType: aws.String("NONE")})
	if code(err) != "ConflictException" {
		t.Errorf("a second PutMethod: %v", err)
	}
	_, err = c.PutMethod(ctx, &apigw.PutMethodInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("POST"), AuthorizationType: aws.String("CUSTOM"), AuthorizerId: aws.String("nope")})
	if code(err) != "BadRequestException" {
		t.Errorf("an authorizer that doesn't exist: %v", err)
	}
	_, err = c.PutIntegration(ctx, &apigw.PutIntegrationInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("GET"), Type: types.IntegrationTypeHttp})
	if code(err) != "BadRequestException" {
		t.Errorf("an HTTP integration with no URI: %v", err)
	}
	_, err = c.GetIntegration(ctx, &apigw.GetIntegrationInput{RestApiId: &api, ResourceId: &root, HttpMethod: aws.String("GET")})
	if code(err) != "NotFoundException" {
		t.Errorf("a method that isn't there: %v", err)
	}

	_, err = c.UpdateMethod(ctx, &apigw.UpdateMethodInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("GET"), PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/apiKeyRequired"), Value: aws.String("false")},
		{Op: types.OpAdd, Path: aws.String("/requestParameters/method.request.querystring.q"), Value: aws.String("true")},
		{Op: types.OpRemove, Path: aws.String("/requestParameters/method.request.path.petId")},
	}})
	e.must(err)
	_, err = c.UpdateIntegration(ctx, &apigw.UpdateIntegrationInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("GET"), PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/uri"), Value: aws.String("http://other.internal/{petId}")},
		{Op: types.OpReplace, Path: aws.String("/timeoutInMillis"), Value: aws.String("1000")},
		{Op: types.OpAdd, Path: aws.String("/requestTemplates/application~1json"), Value: aws.String("{}")},
	}})
	e.must(err)
	m, err = c.GetMethod(ctx, &apigw.GetMethodInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("GET")})
	e.must(err)
	if aws.ToBool(m.ApiKeyRequired) || len(m.RequestParameters) != 1 || !m.RequestParameters["method.request.querystring.q"] ||
		aws.ToString(m.MethodIntegration.Uri) != "http://other.internal/{petId}" || m.MethodIntegration.TimeoutInMillis != 1000 || m.MethodIntegration.RequestTemplates["application/json"] != "{}" {
		t.Errorf("after the patches: %+v %+v", m, m.MethodIntegration)
	}
	_, err = c.DeleteIntegrationResponse(ctx, &apigw.DeleteIntegrationResponseInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("GET"), StatusCode: aws.String("200")})
	e.must(err)
	_, err = c.DeleteMethodResponse(ctx, &apigw.DeleteMethodResponseInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("GET"), StatusCode: aws.String("200")})
	e.must(err)
	_, err = c.DeleteIntegration(ctx, &apigw.DeleteIntegrationInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("GET")})
	e.must(err)
	_, err = c.DeleteMethod(ctx, &apigw.DeleteMethodInput{RestApiId: &api, ResourceId: &pet, HttpMethod: aws.String("GET")})
	e.must(err)

	// Moving a resource moves its subtree's paths.
	_, err = c.UpdateResource(ctx, &apigw.UpdateResourceInput{RestApiId: &api, ResourceId: &pets, PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/pathPart"), Value: aws.String("animals")}}})
	e.must(err)
	got, err := c.GetResource(ctx, &apigw.GetResourceInput{RestApiId: &api, ResourceId: &pet})
	e.must(err)
	if aws.ToString(got.Path) != "/animals/{petId}" {
		t.Errorf("child path after a rename = %s", aws.ToString(got.Path))
	}
	_, err = c.DeleteResource(ctx, &apigw.DeleteResourceInput{RestApiId: &api, ResourceId: &pets})
	e.must(err)
	_, err = c.GetResource(ctx, &apigw.GetResourceInput{RestApiId: &api, ResourceId: &pet})
	if code(err) != "NotFoundException" {
		t.Errorf("a child of a deleted resource: %v", err)
	}
	_, err = c.DeleteResource(ctx, &apigw.DeleteResourceInput{RestApiId: &api, ResourceId: &root})
	if code(err) != "BadRequestException" {
		t.Errorf("deleting the root: %v", err)
	}
}

func TestDeploymentsAndStages(t *testing.T) {
	e := start(t)
	c := e.c
	ctx := e.ctx()
	api, root := e.newAPI("stages")
	_, err := c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: &api})
	if code(err) != "BadRequestException" || !strings.Contains(err.Error(), "doesn't contain any methods") {
		t.Errorf("deploying an API with no methods: %v", err)
	}
	res := e.resource(api, root, "x")
	_, err = c.PutMethod(ctx, &apigw.PutMethodInput{RestApiId: &api, ResourceId: &res, HttpMethod: aws.String("GET"), AuthorizationType: aws.String("NONE")})
	e.must(err)
	_, err = c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: &api})
	if code(err) != "BadRequestException" || !strings.Contains(err.Error(), "No integration defined for method") {
		t.Errorf("deploying a method with no integration: %v", err)
	}
	e.mock(api, e.resource(api, root, "y"), "GET", "", nil)
	_, err = c.DeleteMethod(ctx, &apigw.DeleteMethodInput{RestApiId: &api, ResourceId: &res, HttpMethod: aws.String("GET")})
	e.must(err)

	dep, err := c.CreateDeployment(ctx, &apigw.CreateDeploymentInput{RestApiId: &api, Description: aws.String("first")})
	e.must(err)
	if aws.ToString(dep.Description) != "first" || dep.CreatedDate == nil || len(aws.ToString(dep.Id)) != 10 {
		t.Errorf("deployment = %+v", dep)
	}
	stage, err := c.CreateStage(ctx, &apigw.CreateStageInput{RestApiId: &api, StageName: aws.String("dev"), DeploymentId: dep.Id, Variables: map[string]string{"a": "1"},
		CacheClusterEnabled: true, Tags: map[string]string{"env": "dev"}, TracingEnabled: true})
	e.must(err)
	if !stage.CacheClusterEnabled || stage.CacheClusterStatus != types.CacheClusterStatusAvailable || stage.CacheClusterSize != "0.5" ||
		stage.Variables["a"] != "1" || stage.Tags["env"] != "dev" || !stage.TracingEnabled || stage.MethodSettings == nil {
		t.Errorf("stage = %+v", stage)
	}
	_, err = c.CreateStage(ctx, &apigw.CreateStageInput{RestApiId: &api, StageName: aws.String("dev"), DeploymentId: dep.Id})
	if code(err) != "ConflictException" {
		t.Errorf("a second stage with the name: %v", err)
	}
	_, err = c.CreateStage(ctx, &apigw.CreateStageInput{RestApiId: &api, StageName: aws.String("x"), DeploymentId: aws.String("nope123456")})
	if code(err) != "NotFoundException" {
		t.Errorf("a deployment that isn't there: %v", err)
	}
	_, err = c.DeleteDeployment(ctx, &apigw.DeleteDeploymentInput{RestApiId: &api, DeploymentId: dep.Id})
	if code(err) != "BadRequestException" {
		t.Errorf("deleting a deployment a stage uses: %v", err)
	}

	_, err = c.UpdateStage(ctx, &apigw.UpdateStageInput{RestApiId: &api, StageName: aws.String("dev"), PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/variables/a"), Value: aws.String("2")},
		{Op: types.OpAdd, Path: aws.String("/variables/b"), Value: aws.String("3")},
		{Op: types.OpReplace, Path: aws.String("/cacheClusterEnabled"), Value: aws.String("false")},
		{Op: types.OpReplace, Path: aws.String("/*~1*/metrics/enabled"), Value: aws.String("true")},
		{Op: types.OpReplace, Path: aws.String("/*~1*/logging/loglevel"), Value: aws.String("ERROR")},
		{Op: types.OpReplace, Path: aws.String("/~1x/GET/caching/ttlInSeconds"), Value: aws.String("60")},
	}})
	e.must(err)
	got, err := c.GetStage(ctx, &apigw.GetStageInput{RestApiId: &api, StageName: aws.String("dev")})
	e.must(err)
	all := got.MethodSettings["*/*"]
	one := got.MethodSettings["x/GET"]
	if got.Variables["a"] != "2" || got.Variables["b"] != "3" || got.CacheClusterEnabled || got.CacheClusterStatus != types.CacheClusterStatusNotAvailable ||
		!all.MetricsEnabled || aws.ToString(all.LoggingLevel) != "ERROR" || all.ThrottlingBurstLimit != -1 || all.CacheTtlInSeconds != 300 || !all.RequireAuthorizationForCacheControl ||
		one.CacheTtlInSeconds != 60 {
		t.Errorf("after UpdateStage = %+v\n%+v\n%+v", got, all, one)
	}
	_, err = c.FlushStageCache(ctx, &apigw.FlushStageCacheInput{RestApiId: &api, StageName: aws.String("dev")})
	e.must(err)
	_, err = c.FlushStageCache(ctx, &apigw.FlushStageCacheInput{RestApiId: &api, StageName: aws.String("nope")})
	if code(err) != "NotFoundException" {
		t.Errorf("flushing a stage that isn't there: %v", err)
	}
	stages, err := c.GetStages(ctx, &apigw.GetStagesInput{RestApiId: &api})
	e.must(err)
	if len(stages.Item) != 1 {
		t.Errorf("stages = %d", len(stages.Item))
	}
	_, err = c.DeleteStage(ctx, &apigw.DeleteStageInput{RestApiId: &api, StageName: aws.String("dev")})
	e.must(err)
	_, err = c.DeleteDeployment(ctx, &apigw.DeleteDeploymentInput{RestApiId: &api, DeploymentId: dep.Id})
	e.must(err)
	_, err = c.GetSdk(ctx, &apigw.GetSdkInput{RestApiId: &api, StageName: aws.String("dev"), SdkType: aws.String("javascript")})
	if code(err) != "NotFoundException" || !strings.Contains(err.Error(), "Invalid stage identifier") {
		t.Errorf("GetSdk on a deleted stage: %v", err)
	}
}

func TestAuthorizersModelsValidatorsAndDocs(t *testing.T) {
	e := start(t)
	c := e.c
	ctx := e.ctx()
	api, root := e.newAPI("things")

	a, err := c.CreateAuthorizer(ctx, &apigw.CreateAuthorizerInput{RestApiId: &api, Name: aws.String("a"), Type: types.AuthorizerTypeRequest,
		AuthorizerUri:  aws.String("arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/arn:aws:lambda:us-east-1:000000000000:function:f/invocations"),
		IdentitySource: aws.String("method.request.header.X")})
	e.must(err)
	_, err = c.UpdateAuthorizer(ctx, &apigw.UpdateAuthorizerInput{RestApiId: &api, AuthorizerId: a.Id, PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/authorizerResultTtlInSeconds"), Value: aws.String("60")},
		{Op: types.OpReplace, Path: aws.String("/name"), Value: aws.String("b")}}})
	e.must(err)
	got, err := c.GetAuthorizer(ctx, &apigw.GetAuthorizerInput{RestApiId: &api, AuthorizerId: a.Id})
	e.must(err)
	if aws.ToString(got.Name) != "b" || aws.ToInt32(got.AuthorizerResultTtlInSeconds) != 60 {
		t.Errorf("authorizer = %+v", got)
	}
	_, err = c.CreateAuthorizer(ctx, &apigw.CreateAuthorizerInput{RestApiId: &api, Name: aws.String("bad"), Type: types.AuthorizerTypeCognitoUserPools})
	if code(err) != "BadRequestException" {
		t.Errorf("a Cognito authorizer with no pool: %v", err)
	}
	// A method may only use an authorizer that exists, and a deleted one is gone.
	res := e.resource(api, root, "r")
	_, err = c.PutMethod(ctx, &apigw.PutMethodInput{RestApiId: &api, ResourceId: &res, HttpMethod: aws.String("GET"), AuthorizationType: aws.String("CUSTOM"), AuthorizerId: a.Id})
	e.must(err)
	_, err = c.DeleteAuthorizer(ctx, &apigw.DeleteAuthorizerInput{RestApiId: &api, AuthorizerId: a.Id})
	e.must(err)
	_, err = c.GetAuthorizer(ctx, &apigw.GetAuthorizerInput{RestApiId: &api, AuthorizerId: a.Id})
	if code(err) != "NotFoundException" {
		t.Errorf("deleted authorizer: %v", err)
	}

	_, err = c.CreateModel(ctx, &apigw.CreateModelInput{RestApiId: &api, Name: aws.String("M"), ContentType: aws.String("application/json"), Schema: aws.String(`{"type":"object"}`)})
	e.must(err)
	_, err = c.CreateModel(ctx, &apigw.CreateModelInput{RestApiId: &api, Name: aws.String("M"), ContentType: aws.String("application/json")})
	if code(err) != "ConflictException" {
		t.Errorf("a second model with the name: %v", err)
	}
	_, err = c.CreateModel(ctx, &apigw.CreateModelInput{RestApiId: &api, Name: aws.String("Bad"), ContentType: aws.String("application/json"), Schema: aws.String(`{`)})
	if code(err) != "BadRequestException" {
		t.Errorf("a schema that isn't JSON: %v", err)
	}
	_, err = c.UpdateModel(ctx, &apigw.UpdateModelInput{RestApiId: &api, ModelName: aws.String("M"), PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/schema"), Value: aws.String(`{"type":"array"}`)}}})
	e.must(err)
	model, err := c.GetModel(ctx, &apigw.GetModelInput{RestApiId: &api, ModelName: aws.String("M")})
	e.must(err)
	if aws.ToString(model.Schema) != `{"type":"array"}` || aws.ToString(model.Id) == "" {
		t.Errorf("model = %+v", model)
	}

	v, err := c.CreateRequestValidator(ctx, &apigw.CreateRequestValidatorInput{RestApiId: &api, Name: aws.String("v"), ValidateRequestBody: true})
	e.must(err)
	if !v.ValidateRequestBody || v.ValidateRequestParameters {
		t.Errorf("validator = %+v", v)
	}
	_, err = c.UpdateRequestValidator(ctx, &apigw.UpdateRequestValidatorInput{RestApiId: &api, RequestValidatorId: v.Id, PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/validateRequestParameters"), Value: aws.String("true")}}})
	e.must(err)
	vs, err := c.GetRequestValidators(ctx, &apigw.GetRequestValidatorsInput{RestApiId: &api})
	e.must(err)
	if len(vs.Items) != 1 || !vs.Items[0].ValidateRequestParameters {
		t.Errorf("validators = %+v", vs.Items)
	}

	part, err := c.CreateDocumentationPart(ctx, &apigw.CreateDocumentationPartInput{RestApiId: &api, Location: &types.DocumentationPartLocation{Type: types.DocumentationPartTypeApi}, Properties: aws.String(`{"info":{"description":"x"}}`)})
	e.must(err)
	_, err = c.UpdateDocumentationPart(ctx, &apigw.UpdateDocumentationPartInput{RestApiId: &api, DocumentationPartId: part.Id, PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/properties"), Value: aws.String(`{"info":{"description":"y"}}`)}}})
	e.must(err)
	gp, err := c.GetDocumentationPart(ctx, &apigw.GetDocumentationPartInput{RestApiId: &api, DocumentationPartId: part.Id})
	e.must(err)
	if !strings.Contains(aws.ToString(gp.Properties), `"y"`) || gp.Location.Type != types.DocumentationPartTypeApi {
		t.Errorf("documentation part = %+v", gp)
	}
	_, err = c.CreateDocumentationVersion(ctx, &apigw.CreateDocumentationVersionInput{RestApiId: &api, DocumentationVersion: aws.String("v1"), Description: aws.String("first")})
	e.must(err)
	ver, err := c.GetDocumentationVersion(ctx, &apigw.GetDocumentationVersionInput{RestApiId: &api, DocumentationVersion: aws.String("v1")})
	e.must(err)
	if aws.ToString(ver.Version) != "v1" || aws.ToString(ver.Description) != "first" {
		t.Errorf("documentation version = %+v", ver)
	}
	_, err = c.CreateDocumentationVersion(ctx, &apigw.CreateDocumentationVersionInput{RestApiId: &api, DocumentationVersion: aws.String("v1")})
	if code(err) != "ConflictException" {
		t.Errorf("a second documentation version: %v", err)
	}
}

func TestKeysPlansDomainsAccountAndTags(t *testing.T) {
	e := start(t)
	c := e.c
	ctx := e.ctx()

	key, err := c.CreateApiKey(ctx, &apigw.CreateApiKeyInput{Name: aws.String("k"), Value: aws.String("abcdefghij0123456789"), Enabled: true, Tags: map[string]string{"a": "1"}})
	e.must(err)
	if aws.ToString(key.Value) != "abcdefghij0123456789" {
		t.Errorf("value = %q", aws.ToString(key.Value))
	}
	_, err = c.CreateApiKey(ctx, &apigw.CreateApiKeyInput{Name: aws.String("k2"), Value: aws.String("abcdefghij0123456789")})
	if code(err) != "ConflictException" {
		t.Errorf("a duplicate value: %v", err)
	}
	_, err = c.CreateApiKey(ctx, &apigw.CreateApiKeyInput{Name: aws.String("k3"), Value: aws.String("short")})
	if code(err) != "BadRequestException" {
		t.Errorf("a short value: %v", err)
	}
	_, err = c.UpdateApiKey(ctx, &apigw.UpdateApiKeyInput{ApiKey: key.Id, PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/enabled"), Value: aws.String("false")}, {Op: types.OpReplace, Path: aws.String("/name"), Value: aws.String("renamed")}}})
	e.must(err)
	k, err := c.GetApiKey(ctx, &apigw.GetApiKeyInput{ApiKey: key.Id})
	e.must(err)
	if k.Enabled || aws.ToString(k.Name) != "renamed" || k.Value != nil {
		t.Errorf("key = %+v", k)
	}

	plan, err := c.CreateUsagePlan(ctx, &apigw.CreateUsagePlanInput{Name: aws.String("p"), Throttle: &types.ThrottleSettings{BurstLimit: 10, RateLimit: 5},
		Quota: &types.QuotaSettings{Limit: 100, Period: types.QuotaPeriodTypeWeek, Offset: 1}, ApiStages: []types.ApiStage{{ApiId: aws.String("abc"), Stage: aws.String("s")}}})
	e.must(err)
	if plan.Quota.Limit != 100 || plan.Quota.Period != types.QuotaPeriodTypeWeek || plan.Throttle.RateLimit != 5 || len(plan.ApiStages) != 1 {
		t.Errorf("plan = %+v", plan)
	}
	_, err = c.CreateUsagePlan(ctx, &apigw.CreateUsagePlanInput{Name: aws.String("bad"), Quota: &types.QuotaSettings{Limit: 1, Period: "YEAR"}})
	if code(err) != "BadRequestException" {
		t.Errorf("a quota period of YEAR: %v", err)
	}
	_, err = c.UpdateUsagePlan(ctx, &apigw.UpdateUsagePlanInput{UsagePlanId: plan.Id, PatchOperations: []types.PatchOperation{
		{Op: types.OpReplace, Path: aws.String("/quota/limit"), Value: aws.String("200")},
		{Op: types.OpReplace, Path: aws.String("/throttle/rateLimit"), Value: aws.String("7.5")},
		{Op: types.OpAdd, Path: aws.String("/apiStages"), Value: aws.String("def:prod")},
		{Op: types.OpRemove, Path: aws.String("/apiStages"), Value: aws.String("abc:s")},
	}})
	e.must(err)
	gotPlan, err := c.GetUsagePlan(ctx, &apigw.GetUsagePlanInput{UsagePlanId: plan.Id})
	e.must(err)
	if gotPlan.Quota.Limit != 200 || gotPlan.Throttle.RateLimit != 7.5 || len(gotPlan.ApiStages) != 1 || aws.ToString(gotPlan.ApiStages[0].ApiId) != "def" {
		t.Errorf("after UpdateUsagePlan = %+v", gotPlan)
	}
	upk, err := c.CreateUsagePlanKey(ctx, &apigw.CreateUsagePlanKeyInput{UsagePlanId: plan.Id, KeyId: key.Id, KeyType: aws.String("API_KEY")})
	e.must(err)
	if aws.ToString(upk.Id) != aws.ToString(key.Id) || aws.ToString(upk.Name) != "renamed" || aws.ToString(upk.Value) != "abcdefghij0123456789" {
		t.Errorf("usage plan key = %+v", upk)
	}
	keys, err := c.GetUsagePlanKeys(ctx, &apigw.GetUsagePlanKeysInput{UsagePlanId: plan.Id})
	e.must(err)
	if len(keys.Items) != 1 {
		t.Errorf("usage plan keys = %d", len(keys.Items))
	}
	plans, err := c.GetUsagePlans(ctx, &apigw.GetUsagePlansInput{KeyId: key.Id})
	e.must(err)
	if len(plans.Items) != 1 {
		t.Errorf("plans for the key = %d", len(plans.Items))
	}
	_, err = c.DeleteApiKey(ctx, &apigw.DeleteApiKeyInput{ApiKey: key.Id})
	e.must(err)
	keys, err = c.GetUsagePlanKeys(ctx, &apigw.GetUsagePlanKeysInput{UsagePlanId: plan.Id})
	e.must(err)
	if len(keys.Items) != 0 {
		t.Error("deleting a key left it in the plan")
	}
	_, err = c.DeleteUsagePlan(ctx, &apigw.DeleteUsagePlanInput{UsagePlanId: plan.Id})
	e.must(err)

	api, _ := e.newAPI("mapped")
	d, err := c.CreateDomainName(ctx, &apigw.CreateDomainNameInput{DomainName: aws.String("Api.Example.com"), RegionalCertificateArn: aws.String("arn:aws:acm:us-east-1:000000000000:certificate/x"),
		EndpointConfiguration: &types.EndpointConfiguration{Types: []types.EndpointType{types.EndpointTypeRegional}}})
	e.must(err)
	if aws.ToString(d.DomainName) != "api.example.com" || aws.ToString(d.RegionalDomainName) == "" {
		t.Errorf("domain = %+v", d)
	}
	_, err = c.CreateBasePathMapping(ctx, &apigw.CreateBasePathMappingInput{DomainName: d.DomainName, RestApiId: &api, Stage: aws.String("prod"), BasePath: aws.String("v1")})
	e.must(err)
	_, err = c.CreateBasePathMapping(ctx, &apigw.CreateBasePathMappingInput{DomainName: d.DomainName, RestApiId: &api})
	e.must(err)
	maps, err := c.GetBasePathMappings(ctx, &apigw.GetBasePathMappingsInput{DomainName: d.DomainName})
	e.must(err)
	if len(maps.Items) != 2 {
		t.Errorf("mappings = %d", len(maps.Items))
	}
	bp, err := c.GetBasePathMapping(ctx, &apigw.GetBasePathMappingInput{DomainName: d.DomainName, BasePath: aws.String("(none)")})
	e.must(err)
	if aws.ToString(bp.RestApiId) != api {
		t.Errorf("mapping = %+v", bp)
	}
	_, err = c.CreateBasePathMapping(ctx, &apigw.CreateBasePathMappingInput{DomainName: d.DomainName, RestApiId: &api, BasePath: aws.String("v1")})
	if code(err) != "ConflictException" {
		t.Errorf("a duplicate base path: %v", err)
	}
	_, err = c.DeleteDomainName(ctx, &apigw.DeleteDomainNameInput{DomainName: d.DomainName})
	e.must(err)

	acct, err := c.GetAccount(ctx, &apigw.GetAccountInput{})
	e.must(err)
	if acct.ThrottleSettings.RateLimit != 10000 || acct.ThrottleSettings.BurstLimit != 5000 {
		t.Errorf("account = %+v", acct)
	}
	_, err = c.UpdateAccount(ctx, &apigw.UpdateAccountInput{PatchOperations: []types.PatchOperation{{Op: types.OpReplace, Path: aws.String("/cloudwatchRoleArn"), Value: aws.String("arn:aws:iam::000000000000:role/cw")}}})
	e.must(err)
	acct, err = c.GetAccount(ctx, &apigw.GetAccountInput{})
	e.must(err)
	if aws.ToString(acct.CloudwatchRoleArn) != "arn:aws:iam::000000000000:role/cw" {
		t.Errorf("account after update = %+v", acct)
	}

	arn := "arn:aws:apigateway:us-east-1::/restapis/" + api
	_, err = c.TagResource(ctx, &apigw.TagResourceInput{ResourceArn: &arn, Tags: map[string]string{"x": "1", "y": "2"}})
	e.must(err)
	_, err = c.UntagResource(ctx, &apigw.UntagResourceInput{ResourceArn: &arn, TagKeys: []string{"y"}})
	e.must(err)
	tags, err := c.GetTags(ctx, &apigw.GetTagsInput{ResourceArn: &arn})
	e.must(err)
	if len(tags.Tags) != 1 || tags.Tags["x"] != "1" {
		t.Errorf("tags = %v", tags.Tags)
	}
	got, err := c.GetRestApi(ctx, &apigw.GetRestApiInput{RestApiId: &api})
	e.must(err)
	if got.Tags["x"] != "1" {
		t.Errorf("the tags aren't on the API: %v", got.Tags)
	}
	bad := "arn:aws:apigateway:us-east-1::/restapis/nope123456"
	_, err = c.GetTags(ctx, &apigw.GetTagsInput{ResourceArn: &bad})
	if code(err) != "NotFoundException" {
		t.Errorf("tags of a missing API: %v", err)
	}
}

const petStore = `{
  "openapi": "3.0.1",
  "info": {"title": "imported", "version": "1"},
  "paths": {
    "/hello": {"get": {
      "responses": {"200": {"description": "ok"}},
      "x-amazon-apigateway-integration": {"type": "mock", "requestTemplates": {"application/json": "{\"statusCode\": 200}"},
        "responses": {"default": {"statusCode": "200", "responseTemplates": {"application/json": "{\"hello\": \"world\"}"}}}}
    }}
  }
}`

func TestImportDeployCallAndExport(t *testing.T) {
	e := start(t)
	c := e.c
	ctx := e.ctx()
	imp, err := c.ImportRestApi(ctx, &apigw.ImportRestApiInput{Body: []byte(petStore)})
	e.must(err)
	api := aws.ToString(imp.Id)
	if aws.ToString(imp.Name) != "imported" {
		t.Errorf("name = %s", aws.ToString(imp.Name))
	}
	e.deploy(api, "prod", nil)
	expect(t, e.get(api, "prod", "/hello"), 200, `{"hello": "world"}`)

	for _, kind := range []string{"oas30", "swagger"} {
		out, err := c.GetExport(ctx, &apigw.GetExportInput{RestApiId: &api, StageName: aws.String("prod"), ExportType: aws.String(kind)})
		e.must(err)
		var spec map[string]any
		if err := json.Unmarshal(out.Body, &spec); err != nil {
			t.Fatalf("%s export isn't JSON: %v\n%s", kind, err, out.Body)
		}
		if _, ok := spec["paths"].(map[string]any)["/hello"]; !ok || aws.ToString(out.ContentType) != "application/json" {
			t.Errorf("%s export = %s", kind, out.Body)
		}
		integ := spec["paths"].(map[string]any)["/hello"].(map[string]any)["get"].(map[string]any)["x-amazon-apigateway-integration"].(map[string]any)
		if integ["type"] != "mock" {
			t.Errorf("%s export integration = %v", kind, integ)
		}
	}
	// A YAML export comes from the Accept header, which the SDK always sets
	// to JSON, so ask the handler directly.
	req := httptest.NewRequest("GET", "/restapis/"+api+"/stages/prod/exports/oas30", nil).
		WithContext(protocol.WithCaller(ctx, protocol.Caller{Account: account, Region: "us-east-1"}))
	req.Header.Set("Accept", "application/yaml")
	rec := httptest.NewRecorder()
	e.svc.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/yaml" || !strings.Contains(rec.Body.String(), "openapi: 3.0.1") {
		t.Errorf("YAML export = %d %s", rec.Code, rec.Body)
	}

	// PutRestApi merges by default, or overwrites.
	more := `{"openapi":"3.0.1","info":{"title":"x"},"paths":{"/more":{"get":{"x-amazon-apigateway-integration":{"type":"mock"}}}}}`
	_, err = c.PutRestApi(ctx, &apigw.PutRestApiInput{RestApiId: &api, Body: []byte(more)})
	e.must(err)
	paths := func() []string {
		res, err := c.GetResources(ctx, &apigw.GetResourcesInput{RestApiId: &api})
		e.must(err)
		var out []string
		for _, r := range res.Items {
			out = append(out, aws.ToString(r.Path))
		}
		sort.Strings(out)
		return out
	}
	if got := strings.Join(paths(), " "); got != "/ /hello /more" {
		t.Errorf("after a merge: %s", got)
	}
	_, err = c.PutRestApi(ctx, &apigw.PutRestApiInput{RestApiId: &api, Body: []byte(more), Mode: types.PutModeOverwrite})
	e.must(err)
	if got := strings.Join(paths(), " "); got != "/ /more" {
		t.Errorf("after an overwrite: %s", got)
	}
	// The name stays what it was; Terraform sets it separately.
	got, err := c.GetRestApi(ctx, &apigw.GetRestApiInput{RestApiId: &api})
	e.must(err)
	if aws.ToString(got.Name) != "imported" {
		t.Errorf("PutRestApi changed the name to %s", aws.ToString(got.Name))
	}
	_, err = c.ImportRestApi(ctx, &apigw.ImportRestApiInput{Body: []byte(`{"openapi":"3.0.1","info":{"title":"t"},"paths":{"/a":{"get":{"x-amazon-apigateway-integration":{"type":"bogus"}}}}}`)})
	if code(err) != "BadRequestException" {
		t.Errorf("a bad integration type: %v", err)
	}
	if apis, _ := c.GetRestApis(ctx, &apigw.GetRestApisInput{}); len(apis.Items) != 1 {
		t.Errorf("a failed import left %d APIs", len(apis.Items))
	}
}
