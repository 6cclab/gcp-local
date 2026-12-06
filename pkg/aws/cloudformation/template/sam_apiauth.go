package template

import (
	"regexp"
	"strings"
)

// What SAM adds to a REST API's definition: authorizers and who may call
// each method, CORS preflight methods, models and request validation, and
// the resource policy. SAM edits the API's OpenAPI document as it expands the
// events, so these apply to an API whose body SAM builds from its events
// (one without DefinitionBody or DefinitionUri).

const anyMethod = "x-amazon-apigateway-any-method"

// apiEventInfo is what an Api event says about its method, for the edits that
// need the whole API.
type apiEventInfo struct {
	fn           *fnContext
	path, method string
	auth         Object
	requestModel Object
}

var apiAuthProperties = []string{"DefaultAuthorizer", "Authorizers", "AddDefaultAuthorizerToCorsPreflight", "AddApiKeyRequiredToCorsPreflight",
	"ApiKeyRequired", "InvokeRole", "ResourcePolicy", "UsagePlan"}

var eventAuthProperties = []string{"Authorizer", "ApiKeyRequired", "AuthorizationScopes", "InvokeRole", "ResourcePolicy", "OverrideApiAuth"}

// usesDefinitionEdits reports whether the API asks for an edit of its
// definition.
func (m *apiModel) usesDefinitionEdits() bool {
	auth := obj(m.props["Auth"])
	for key := range auth {
		if key != "UsagePlan" {
			return true
		}
	}
	return m.props["Cors"] != nil || m.props["Models"] != nil
}

type authorizer struct {
	name       string
	definition Object
	scopes     []any
	function   any
}

func (s *sam) authorizers(m *apiModel, auth Object) (map[string]*authorizer, error) {
	out := map[string]*authorizer{}
	defined := obj(auth["Authorizers"])
	for _, name := range Keys(defined) {
		a := obj(defined[name])
		if a == nil {
			return nil, samError(m.id, "Authorizer %s must be an object.", name)
		}
		identity := obj(a["Identity"])
		switch {
		case a["UserPoolArn"] != nil:
			if err := checkProperties(m.id, "Authorizer "+name, a, "UserPoolArn", "Identity", "AuthorizationScopes"); err != nil {
				return nil, err
			}
			pools := a["UserPoolArn"]
			if _, isList := pools.([]any); !isList {
				pools = []any{pools}
			}
			cognito := Object{"type": "cognito_user_pools", "providerARNs": pools}
			if v := identity["ValidationExpression"]; v != nil {
				cognito["identityValidationExpression"] = v
			}
			header := any("Authorization")
			if v := identity["Header"]; v != nil {
				header = v
			}
			out[name] = &authorizer{name: name, scopes: list(a["AuthorizationScopes"]), definition: Object{
				"type": "apiKey", "name": header, "in": "header", "x-amazon-apigateway-authtype": "cognito_user_pools", "x-amazon-apigateway-authorizer": cognito,
			}}
		case a["FunctionArn"] != nil:
			if err := checkProperties(m.id, "Authorizer "+name, a, "FunctionArn", "FunctionPayloadType", "FunctionInvokeRole", "Identity", "AuthorizationScopes"); err != nil {
				return nil, err
			}
			kind := "token"
			switch a["FunctionPayloadType"] {
			case nil, "TOKEN":
			case "REQUEST":
				kind = "request"
			default:
				return nil, samError(m.id, "Authorizer %s has FunctionPayloadType %v, which must be TOKEN or REQUEST.", name, a["FunctionPayloadType"])
			}
			lambda := Object{"type": kind, "authorizerUri": subWith(
				"arn:${AWS::Partition}:apigateway:${AWS::Region}:lambda:path/2015-03-31/functions/${__FunctionArn__}/invocations", Object{"__FunctionArn__": a["FunctionArn"]})}
			if v := a["FunctionInvokeRole"]; v != nil {
				lambda["authorizerCredentials"] = v
			}
			if v, ok := identity["ReauthorizeEvery"]; ok {
				lambda["authorizerResultTtlInSeconds"] = v
			}
			name2 := any("Authorization")
			if kind == "token" {
				if v := identity["Header"]; v != nil {
					name2 = v
				}
				if v := identity["ValidationExpression"]; v != nil {
					lambda["identityValidationExpression"] = v
				}
			} else {
				name2 = "Unused"
				var sources []string
				for _, source := range []struct{ key, prefix string }{{"Headers", "method.request.header."}, {"QueryStrings", "method.request.querystring."},
					{"StageVariables", "stageVariables."}, {"Context", "context."}} {
					for _, item := range list(identity[source.key]) {
						text, ok := item.(string)
						if !ok {
							return nil, samError(m.id, "Authorizer %s Identity.%s must list plain names.", name, source.key)
						}
						sources = append(sources, source.prefix+text)
					}
				}
				if len(sources) > 0 {
					lambda["identitySource"] = strings.Join(sources, ", ")
				}
			}
			out[name] = &authorizer{name: name, function: a["FunctionArn"], definition: Object{
				"type": "apiKey", "name": name2, "in": "header", "x-amazon-apigateway-authtype": "custom", "x-amazon-apigateway-authorizer": lambda,
			}}
		default:
			return nil, samError(m.id, "Authorizer %s needs a UserPoolArn (Cognito) or a FunctionArn (Lambda).", name)
		}
	}
	return out, nil
}

var corsHeaders = []struct{ key, header, kind string }{
	{"AllowOrigin", "Access-Control-Allow-Origin", "string"},
	{"AllowMethods", "Access-Control-Allow-Methods", "string"},
	{"AllowHeaders", "Access-Control-Allow-Headers", "string"},
	{"AllowCredentials", "Access-Control-Allow-Credentials", "string"},
	{"MaxAge", "Access-Control-Max-Age", "integer"},
}

// corsMethod is the OPTIONS method SAM adds for a path, a mock integration
// that answers the preflight request.
func corsMethod(id string, cors any, methods string) (Object, error) {
	settings := Object{}
	switch v := cors.(type) {
	case string:
		settings["AllowOrigin"] = v
	case map[string]any:
		if err := checkProperties(id, "Cors", v, "AllowOrigin", "AllowMethods", "AllowHeaders", "AllowCredentials", "MaxAge"); err != nil {
			return nil, err
		}
		settings = Object{}
		for k, item := range v {
			settings[k] = item
		}
	}
	if isIntrinsic(cors) {
		settings = Object{"AllowOrigin": cors}
	}
	if settings["AllowOrigin"] == nil {
		return nil, samError(id, "Unable to add Cors configuration because 'AllowOrigin' not defined.")
	}
	if settings["AllowMethods"] == nil {
		settings["AllowMethods"] = "'" + methods + "'"
	}
	if settings["AllowCredentials"] != true {
		delete(settings, "AllowCredentials")
	} else {
		if settings["AllowOrigin"] == "'*'" {
			return nil, samError(id, "Unable to add Cors configuration because 'AllowCredentials' can not be true when 'AllowOrigin' is \"'*'\" or not set")
		}
		settings["AllowCredentials"] = "'true'"
	}
	headers, parameters := Object{}, Object{}
	for _, h := range corsHeaders {
		if v, ok := settings[h.key]; ok {
			headers[h.header] = Object{"type": h.kind}
			parameters["method.response.header."+h.header] = v
		}
	}
	return Object{
		"summary": "CORS support", "consumes": []any{"application/json"}, "produces": []any{"application/json"},
		"responses": Object{"200": Object{"description": "Default response for CORS method", "headers": headers}},
		"x-amazon-apigateway-integration": Object{
			"type":             "mock",
			"requestTemplates": Object{"application/json": "{\n  \"statusCode\" : 200\n}\n"},
			"responses": Object{"default": Object{"statusCode": "200", "responseParameters": parameters,
				"responseTemplates": Object{"application/json": "{}\n"}}},
		},
	}, nil
}

var httpMethods = []string{"DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT"}

// allowedMethods is what a CORS preflight answers for a path with no
// AllowMethods: the path's methods and OPTIONS.
func allowedMethods(operations Object) string {
	set := map[string]bool{"OPTIONS": true}
	for method := range operations {
		if method == anyMethod {
			for _, name := range httpMethods {
				set[name] = true
			}
			continue
		}
		set[strings.ToUpper(method)] = true
	}
	return strings.Join(Keys(set), ",")
}

// editRESTDefinition applies Auth, Cors, Models and ResourcePolicy to the
// definition SAM builds for an API, and adds the permissions Lambda
// authorizers need.
func (s *sam) editRESTDefinition(m *apiModel, document Object) error {
	auth := obj(m.props["Auth"])
	if auth != nil {
		if err := checkProperties(m.id, "Auth", auth, apiAuthProperties...); err != nil {
			return err
		}
	}
	if !m.managed() {
		if m.usesDefinitionEdits() {
			return samError(m.id, "aws-local applies Auth, Cors, Models and request models only to an API whose definition SAM builds from its events. Remove DefinitionBody and DefinitionUri, or put these in the definition.")
		}
		return nil
	}
	authorizers, err := s.authorizers(m, auth)
	if err != nil {
		return err
	}
	definitions := Object{}
	for _, name := range Keys(obj(m.props["Models"])) {
		definitions[strings.ToLower(name)] = obj(m.props["Models"])[name]
	}
	events := map[string]apiEventInfo{}
	for _, e := range m.events {
		events[e.path+" "+e.method] = e
	}
	securityDefinitions := Object{}
	validators := Object{}
	defaultName, _ := auth["DefaultAuthorizer"].(string)
	if defaultName != "" && defaultName != "AWS_IAM" && defaultName != "NONE" && authorizers[defaultName] == nil {
		return samError(m.id, "Unable to set DefaultAuthorizer because '%s' doesn't exist in the Authorizers of this API.", defaultName)
	}
	apiKey := auth["ApiKeyRequired"] == true
	paths := obj(document["paths"])
	for _, path := range Keys(paths) {
		operations := obj(paths[path])
		for _, method := range Keys(operations) {
			op := obj(operations[method])
			event, hasEvent := events[path+" "+method]
			var security []any
			explicit := false
			scopesFor := func(name string, given any) []any {
				if given != nil {
					return list(given)
				}
				if a := authorizers[name]; a != nil {
					return a.scopes
				}
				return nil
			}
			name := String(event.auth["Authorizer"])
			if name != "" {
				if name != "AWS_IAM" && name != "NONE" && authorizers[name] == nil {
					return eventError(event.fn.id, "Api", "Unable to set Authorizer '%s' on API method '%s' for path '%s' because it isn't defined in the Authorizers of the API.", name, method, path)
				}
				explicit = true
				security = append(security, Object{name: orEmpty(scopesFor(name, event.auth["AuthorizationScopes"]))})
			}
			eventKey := event.auth["ApiKeyRequired"]
			if eventKey == true {
				security = append(security, Object{"api_key": []any{}})
			}
			if !explicit && defaultName != "" {
				security = append(security, Object{defaultName: orEmpty(scopesFor(defaultName, event.auth["AuthorizationScopes"]))})
				name = defaultName
			}
			if apiKey && eventKey == nil {
				security = append(security, Object{"api_key": []any{}})
			}
			if len(security) > 0 {
				op["security"] = security
			}
			if name == "AWS_IAM" {
				if credentials := invokeCredentials(auth["InvokeRole"], event.auth["InvokeRole"]); credentials != nil {
					if integration := obj(op["x-amazon-apigateway-integration"]); integration != nil {
						integration["credentials"] = credentials
					}
				}
			}
			if hasEvent && event.requestModel != nil {
				model := strings.ToLower(String(event.requestModel["Model"]))
				if _, ok := definitions[model]; !ok {
					return eventError(event.fn.id, "Api", "Unable to set RequestModel [%s] on API method [%s] for path [%s] because the related API does not contain the model in its Models.", event.requestModel["Model"], method, path)
				}
				parameter := Object{"in": "body", "name": model, "schema": Object{"$ref": "#/definitions/" + model}}
				if v := event.requestModel["Required"]; v != nil {
					parameter["required"] = v
				}
				op["parameters"] = append(list(op["parameters"]), parameter)
				body, params := event.requestModel["ValidateBody"] == true, event.requestModel["ValidateParameters"] == true
				if body || params {
					validator := map[[2]bool]string{{true, false}: "body-only", {false, true}: "params-only", {true, true}: "body-and-params"}[[2]bool{body, params}]
					op["x-amazon-apigateway-request-validator"] = validator
					validators[validator] = Object{"validateRequestBody": body, "validateRequestParameters": params}
				}
			}
		}
	}
	if m.props["Cors"] != nil {
		for _, path := range Keys(paths) {
			operations := obj(paths[path])
			if operations["options"] != nil {
				continue
			}
			options, err := corsMethod(m.id, m.props["Cors"], allowedMethods(operations))
			if err != nil {
				return err
			}
			var security []any
			if defaultName != "" && auth["AddDefaultAuthorizerToCorsPreflight"] != false {
				security = append(security, Object{defaultName: orEmpty(func() []any {
					if a := authorizers[defaultName]; a != nil {
						return a.scopes
					}
					return nil
				}())})
			}
			if apiKey && auth["AddApiKeyRequiredToCorsPreflight"] != false {
				security = append(security, Object{"api_key": []any{}})
			}
			if len(security) > 0 {
				options["security"] = security
			}
			operations["options"] = options
		}
	}
	// Every authorizer is defined; AWS_IAM and the API key only when a method uses them.
	uses := map[string]bool{}
	for _, path := range Keys(paths) {
		for _, op := range obj(paths[path]) {
			for _, entry := range list(obj(op)["security"]) {
				for name := range obj(entry) {
					uses[name] = true
				}
			}
		}
	}
	for _, name := range Keys(authorizers) {
		securityDefinitions[name] = authorizers[name].definition
	}
	if uses["AWS_IAM"] {
		securityDefinitions["AWS_IAM"] = Object{"type": "apiKey", "name": "Authorization", "in": "header", "x-amazon-apigateway-authtype": "awsSigv4"}
	}
	if uses["api_key"] {
		securityDefinitions["api_key"] = Object{"type": "apiKey", "name": "x-api-key", "in": "header"}
	}
	if len(securityDefinitions) > 0 {
		document["securityDefinitions"] = securityDefinitions
	}
	if len(definitions) > 0 {
		document["definitions"] = definitions
	}
	if len(validators) > 0 {
		document["x-amazon-apigateway-request-validators"] = validators
	}
	for _, name := range Keys(authorizers) {
		a := authorizers[name]
		if a.function == nil {
			continue
		}
		if err := s.add(m.id+name+"AuthorizerPermission", "AWS::Lambda::Permission", Object{
			"Action": "lambda:InvokeFunction", "FunctionName": a.function, "Principal": "apigateway.amazonaws.com",
			"SourceArn": subWith("arn:${AWS::Partition}:execute-api:${AWS::Region}:${AWS::AccountId}:${__ApiId__}/authorizers/*", Object{"__ApiId__": ref(m.id)}),
		}, passthrough(m.attrs)); err != nil {
			return err
		}
	}
	if auth["ResourcePolicy"] != nil {
		statements, err := resourcePolicy(m, paths, auth)
		if err != nil {
			return err
		}
		if len(statements) > 0 {
			document["x-amazon-apigateway-policy"] = Object{"Version": "2012-10-17", "Statement": statements}
		}
	}
	return nil
}

func orEmpty(v []any) []any {
	if v == nil {
		return []any{}
	}
	return v
}

// invokeCredentials is the role API Gateway uses to call the integration of
// a method with AWS_IAM authorization: the caller's own credentials unless
// the API or the event says otherwise.
func invokeCredentials(api, event any) any {
	role := api
	if event != nil {
		role = event
	}
	switch role {
	case nil, "CALLER_CREDENTIALS":
		return "arn:aws:iam::*:user/*"
	case "NONE":
		return nil
	}
	return role
}

// resourcePolicy is the API's resource policy, as SAM writes it: for each
// path, in this order, the Allow and Deny statements of the account lists, and
// for each IP or VPC list an Allow for everyone and a Deny that holds the
// condition. A statement for the same methods that is already there isn't
// added again.
func resourcePolicy(m *apiModel, paths Object, auth Object) ([]any, error) {
	policy := obj(auth["ResourcePolicy"])
	if policy == nil {
		return nil, samError(m.id, "Auth ResourcePolicy must be an object.")
	}
	if err := checkProperties(m.id, "ResourcePolicy", policy, "CustomStatements", "IpRangeWhitelist", "IpRangeBlacklist",
		"SourceVpcWhitelist", "SourceVpcBlacklist", "AwsAccountWhitelist", "AwsAccountBlacklist", "IntrinsicVpcWhitelist", "IntrinsicVpcBlacklist",
		"IntrinsicVpceWhitelist", "IntrinsicVpceBlacklist"); err != nil {
		return nil, err
	}
	stage := m.props["StageName"]
	var statements []any
	add := func(statement Object) {
		for _, existing := range statements {
			if pyJSON(existing) == pyJSON(statement) {
				return
			}
		}
		statements = append(statements, statement)
	}
	for _, path := range Keys(paths) {
		var resources []any
		trimmed := strings.TrimSuffix(path, "/")
		if trimmed == "" {
			trimmed = path
		}
		for _, method := range Keys(obj(paths[path])) {
			verb := "*"
			if method != anyMethod {
				verb = strings.ToUpper(method)
			}
			resources = append(resources, subWith("execute-api:/${__Stage__}/"+verb+trimmed, Object{"__Stage__": stage}))
		}
		statement := func(effect string, principal any, condition Object) Object {
			out := Object{"Effect": effect, "Action": "execute-api:Invoke", "Resource": resources, "Principal": principal}
			if condition != nil {
				out["Condition"] = condition
			}
			return out
		}
		for _, entry := range []struct{ key, effect string }{{"AwsAccountWhitelist", "Allow"}, {"AwsAccountBlacklist", "Deny"}} {
			if accounts := policy[entry.key]; accounts != nil {
				add(statement(entry.effect, Object{"AWS": list(accounts)}, nil))
			}
		}
		pair := func(condition Object) {
			add(statement("Allow", "*", nil))
			add(statement("Deny", "*", condition))
		}
		for _, entry := range []struct{ key, operator string }{{"IpRangeWhitelist", "NotIpAddress"}, {"IpRangeBlacklist", "IpAddress"}} {
			if ips := policy[entry.key]; ips != nil {
				pair(Object{entry.operator: Object{"aws:SourceIp": list(ips)}})
			}
		}
		for _, entry := range []struct{ prefix, operator string }{{"Blacklist", "StringEquals"}, {"Whitelist", "StringNotEquals"}} {
			condition := Object{}
			for _, endpoint := range list(policy["SourceVpc"+entry.prefix]) {
				text, _ := endpoint.(string)
				switch {
				case strings.HasPrefix(text, "vpce-"):
					condition["aws:SourceVpce"] = append(list(condition["aws:SourceVpce"]), endpoint)
				case strings.HasPrefix(text, "vpc-"):
					condition["aws:SourceVpc"] = append(list(condition["aws:SourceVpc"]), endpoint)
				}
			}
			for key, field := range map[string]string{"IntrinsicVpc": "aws:SourceVpc", "IntrinsicVpce": "aws:SourceVpce"} {
				if v := policy[key+entry.prefix]; v != nil {
					condition[field] = append(list(condition[field]), list(v)...)
				}
			}
			if len(condition) > 0 {
				pair(Object{entry.operator: condition})
			}
		}
	}
	for _, custom := range list(policy["CustomStatements"]) {
		statements = append(statements, custom)
	}
	return statements, nil
}

// usagePlan adds the usage plan, API key and usage plan key of an API's
// Auth.UsagePlan. PER_API makes them for the API; SHARED makes one set that
// every API asking for it joins.
func (s *sam) usagePlan(m *apiModel, stageID string) error {
	auth := obj(m.props["Auth"])
	plan := obj(auth["UsagePlan"])
	if plan == nil {
		return nil
	}
	if err := checkProperties(m.id, "UsagePlan", plan, "CreateUsagePlan", "UsagePlanName", "Description", "Quota", "Throttle", "Tags", "CustomerId"); err != nil {
		return err
	}
	kind, _ := plan["CreateUsagePlan"].(string)
	prefix := m.id
	switch kind {
	case "PER_API", "CREATE_NEW":
	case "SHARED":
		prefix = "Serverless"
	case "NONE", "":
		return nil
	default:
		return samError(m.id, "UsagePlan CreateUsagePlan must be PER_API, SHARED or NONE.")
	}
	stage := Object{"ApiId": ref(m.id), "Stage": ref(stageID)}
	key := Object{"RestApiId": ref(m.id), "StageName": ref(stageID)}
	planID, keyID := prefix+"UsagePlan", prefix+"ApiKey"
	if existing := obj(s.out[planID]); existing != nil {
		// A later API joins the shared plan.
		props := obj(existing["Properties"])
		props["ApiStages"] = append(list(props["ApiStages"]), stage)
		existing["DependsOn"] = append(list(existing["DependsOn"]), m.id)
		keyProps := obj(obj(s.out[keyID])["Properties"])
		keyProps["StageKeys"] = append(list(keyProps["StageKeys"]), key)
		return nil
	}
	props := Object{"ApiStages": []any{stage}}
	for _, name := range []string{"UsagePlanName", "Description", "Quota", "Throttle", "Tags"} {
		if v, ok := plan[name]; ok {
			props[name] = v
		}
	}
	if err := s.add(planID, "AWS::ApiGateway::UsagePlan", props, Object{"DependsOn": []any{m.id}}, passthrough(m.attrs)); err != nil {
		return err
	}
	keyProps := Object{"Enabled": true, "StageKeys": []any{key}}
	if v, ok := plan["CustomerId"]; ok {
		keyProps["CustomerId"] = v
	}
	if err := s.add(keyID, "AWS::ApiGateway::ApiKey", keyProps, Object{"DependsOn": []any{planID}}, passthrough(m.attrs)); err != nil {
		return err
	}
	return s.add(prefix+"UsagePlanKey", "AWS::ApiGateway::UsagePlanKey", Object{"KeyId": ref(keyID), "KeyType": "API_KEY", "UsagePlanId": ref(planID)},
		Object{"DependsOn": []any{keyID}}, passthrough(m.attrs))
}

var domainProperties = []string{"DomainName", "CertificateArn", "EndpointConfiguration", "BasePath", "MutualTlsAuthentication",
	"OwnershipVerificationCertificateArn", "SecurityPolicy", "Route53", "NormalizeBasePath"}

// domain adds a custom domain name, a mapping of each base path to the API's
// stage, and the Route 53 records, as SAM's Domain does. Two APIs with the
// same DomainName share the domain.
func (s *sam) domain(m *apiModel, stageID string, http bool) error {
	d := obj(m.props["Domain"])
	if d == nil {
		return nil
	}
	if err := checkProperties(m.id, "Domain", d, domainProperties...); err != nil {
		return err
	}
	name := d["DomainName"]
	if name == nil || d["CertificateArn"] == nil {
		return samError(m.id, "Domain needs a DomainName and a CertificateArn.")
	}
	endpoint := "REGIONAL"
	if v, ok := d["EndpointConfiguration"].(string); ok {
		endpoint = v
	} else if d["EndpointConfiguration"] != nil {
		return samError(m.id, "Domain EndpointConfiguration must be EDGE or REGIONAL.")
	}
	if endpoint != "REGIONAL" && endpoint != "EDGE" || http && endpoint == "EDGE" {
		return samError(m.id, "Domain EndpointConfiguration must be %s.", map[bool]string{true: "REGIONAL", false: "EDGE or REGIONAL"}[http])
	}
	domainID, kind := "ApiGatewayDomainName"+digest10(name), "AWS::ApiGateway::DomainName"
	var props Object
	if http {
		domainID, kind = "ApiGatewayDomainNameV2"+digest10(name), "AWS::ApiGatewayV2::DomainName"
		configuration := Object{"CertificateArn": d["CertificateArn"], "EndpointType": endpoint}
		for _, key := range []string{"SecurityPolicy", "OwnershipVerificationCertificateArn"} {
			if v := d[key]; v != nil {
				configuration[key] = v
			}
		}
		props = Object{"DomainName": name, "DomainNameConfigurations": []any{configuration}, "Tags": Object{"httpapi:createdBy": "SAM"}}
		if v := d["MutualTlsAuthentication"]; v != nil {
			props["MutualTlsAuthentication"] = v
		}
	} else {
		props = Object{"DomainName": name, "EndpointConfiguration": Object{"Types": []any{endpoint}}}
		props[map[string]string{"REGIONAL": "RegionalCertificateArn", "EDGE": "CertificateArn"}[endpoint]] = d["CertificateArn"]
		for _, key := range []string{"MutualTlsAuthentication", "OwnershipVerificationCertificateArn", "SecurityPolicy"} {
			if v := d[key]; v != nil {
				props[key] = v
			}
		}
	}
	if existing := obj(s.out[domainID]); existing != nil {
		if String(existing["Type"]) != kind || pyJSON(existing["Properties"]) != pyJSON(props) {
			return samError(m.id, "Domain %v is already defined with other properties by another API.", name)
		}
	} else if err := s.add(domainID, kind, props, passthrough(m.attrs)); err != nil {
		return err
	}
	paths := list(d["BasePath"])
	mapped := len(paths) > 0
	if !mapped {
		paths = []any{"/"}
	}
	normalize := d["NormalizeBasePath"] != false
	for _, p := range paths {
		path, ok := p.(string)
		if !ok {
			return samError(m.id, "Domain BasePath must be a string or a list of strings.")
		}
		if normalize {
			path = strings.Trim(path, "/")
			path = regexp.MustCompile(`[^A-Za-z0-9._~:@!$&'()*+,;=-]`).ReplaceAllString(path, "")
		}
		if http {
			if err := s.add(m.id+nonAlphanumeric.ReplaceAllString(path, "")+"ApiMapping", "AWS::ApiGatewayV2::ApiMapping",
				Object{"ApiId": ref(m.id), "ApiMappingKey": path, "DomainName": ref(domainID), "Stage": ref(stageID)}, passthrough(m.attrs)); err != nil {
				return err
			}
			continue
		}
		mapping := Object{"DomainName": ref(domainID), "RestApiId": ref(m.id), "Stage": ref(stageID)}
		if mapped {
			mapping["BasePath"] = path
		}
		if err := s.add(m.id+nonAlphanumeric.ReplaceAllString(path, "")+"BasePathMapping", "AWS::ApiGateway::BasePathMapping", mapping, passthrough(m.attrs)); err != nil {
			return err
		}
	}
	return s.records(m, d, domainID, name, endpoint, http)
}

// records adds the Route 53 alias records that point the domain name at the
// API Gateway domain.
func (s *sam) records(m *apiModel, d Object, domainID string, name any, endpoint string, http bool) error {
	r53 := obj(d["Route53"])
	if r53 == nil {
		return nil
	}
	if err := checkProperties(m.id, "Route53", r53, "HostedZoneId", "HostedZoneName", "EvaluateTargetHealth", "DistributionDomainName", "IpV6", "SetIdentifier", "Region"); err != nil {
		return err
	}
	zone, key := r53["HostedZoneId"], "HostedZoneId"
	if zone == nil {
		zone, key = r53["HostedZoneName"], "HostedZoneName"
	}
	if zone == nil {
		return samError(m.id, "Route53 needs a HostedZoneId or a HostedZoneName.")
	}
	var dns, hostedZone any = attr(domainID, "RegionalDomainName"), attr(domainID, "RegionalHostedZoneId")
	if endpoint == "EDGE" {
		// CloudFront's hosted zone.
		dns, hostedZone = attr(domainID, "DistributionDomainName"), "Z2FDTNDATAQYW2"
	}
	if v := r53["DistributionDomainName"]; v != nil {
		dns = v
	}
	record := func(kind string) Object {
		alias := Object{"DNSName": dns, "HostedZoneId": hostedZone}
		if v := r53["EvaluateTargetHealth"]; v != nil {
			alias["EvaluateTargetHealth"] = v
		}
		rs := Object{"Name": name, "Type": kind, "AliasTarget": alias}
		for _, k := range []string{"SetIdentifier", "Region"} {
			if v := r53[k]; v != nil {
				rs[k] = v
			}
		}
		return rs
	}
	sets := []any{record("A")}
	if r53["IpV6"] == true {
		sets = append(sets, record("AAAA"))
	}
	id := "RecordSetGroup" + digest10(zone)
	group := Object{key: zone, "RecordSets": sets}
	if existing := obj(s.out[id]); existing != nil {
		// APIs that share a zone share the group.
		props := obj(existing["Properties"])
		props["RecordSets"] = append(list(props["RecordSets"]), sets...)
		return nil
	}
	return s.add(id, "AWS::Route53::RecordSetGroup", group, passthrough(m.attrs))
}
