package apigateway

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// authResult is what a Lambda authorizer answered, kept for its cache TTL.
type authResult struct {
	policy      any
	simple      *bool
	context     doc
	principalID string
	usageKey    string
	expires     time.Time
}

// authCache holds Lambda authorizer results by API, authorizer and identity.
type authCache struct {
	mu      sync.Mutex
	results map[string]authResult
}

func (c *authCache) get(key string, now time.Time) (authResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.results[key]
	if ok && !now.Before(r.expires) {
		delete(c.results, key)
		return authResult{}, false
	}
	return r, ok
}

func (c *authCache) put(key string, r authResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.results == nil {
		c.results = map[string]authResult{}
	}
	c.results[key] = r
}

func (c *authCache) expire(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, r := range c.results {
		if !now.Before(r.expires) {
			delete(c.results, k)
		}
	}
}

func (c *authCache) forgetAPI(apiID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.results {
		if strings.HasPrefix(k, apiID+"|") {
			delete(c.results, k)
		}
	}
}

func (inv *invocation) methodARN() string {
	path := strings.TrimPrefix(inv.path, "/")
	return fmt.Sprintf("arn:aws:execute-api:%s:%s:%s/%s/%s/%s", inv.loc.region, inv.loc.account, inv.apiID, inv.stageName, inv.httpMethod, path)
}

// authorize checks the method's authorization. It answers the request and
// returns false when the caller isn't let in.
func (inv *invocation) authorize() bool {
	switch typ := str(inv.method, "authorizationType"); typ {
	case "", "NONE":
		return true
	case "AWS_IAM":
		// aws-local doesn't check signatures: a signed request is let in.
		if scope, ok := protocol.SigningScope(inv.r); ok {
			inv.identity["accessKey"] = scope.AccessKey
			inv.identity["userArn"] = "arn:aws:iam::" + inv.loc.account + ":root"
			inv.identity["caller"] = scope.AccessKey
			inv.identity["user"] = scope.AccessKey
			return true
		}
		inv.fail("MISSING_AUTHENTICATION_TOKEN", "")
		return false
	case "CUSTOM", "COGNITO_USER_POOLS":
		a := obj(obj(inv.snap.api, "_authorizers"), str(inv.method, "authorizerId"))
		if a == nil {
			inv.fail("AUTHORIZER_CONFIGURATION_ERROR", "")
			return false
		}
		if str(a, "type") == "COGNITO_USER_POOLS" {
			return inv.authorizeCognito(a)
		}
		return inv.authorizeLambda(a)
	default:
		inv.fail("API_CONFIGURATION_ERROR", "")
		return false
	}
}

// identityValues reads an authorizer's identity sources from the request. ok
// is false when one is missing or empty.
func (inv *invocation) identityValues(a doc) (values []string, ok bool) {
	for _, src := range strings.Split(str(a, "identitySource"), ",") {
		src = strings.TrimSpace(src)
		if src == "" {
			continue
		}
		v, found := inv.methodRequestValue(src)
		if !found || v == "" {
			return nil, false
		}
		values = append(values, v)
	}
	return values, len(values) > 0
}

func (inv *invocation) authorizeLambda(a doc) bool {
	values, ok := inv.identityValues(a)
	if !ok {
		inv.fail("UNAUTHORIZED", "")
		return false
	}
	if re := str(a, "identityValidationExpression"); re != "" && str(a, "type") == "TOKEN" {
		if m, err := regexp.MatchString(re, values[0]); err != nil || !m {
			inv.fail("UNAUTHORIZED", "")
			return false
		}
	}
	ttl := time.Duration(num(a, "authorizerResultTtlInSeconds")) * time.Second
	cacheKey := inv.apiID + "|" + str(a, "id") + "|" + strings.Join(values, "\x00")
	now := inv.s.now()
	result, hit := inv.s.auth.get(cacheKey, now)
	if !hit {
		var err error
		result, err = inv.callAuthorizer(a, values)
		if err != nil {
			return false
		}
		if ttl > 0 {
			result.expires = now.Add(ttl)
			inv.s.auth.put(cacheKey, result)
		}
	}
	arn := inv.methodARN()
	switch evaluatePolicy(result.policy, arn) {
	case verdictAllow:
	case verdictExplicitDeny:
		inv.fail("ACCESS_DENIED", "User is not authorized to access this resource with an explicit deny")
		return false
	default:
		inv.fail("ACCESS_DENIED", "User is not authorized to access this resource")
		return false
	}
	inv.authorizer = doc{"principalId": result.principalID}
	for k, v := range result.context {
		inv.authorizer[k] = v
	}
	inv.usageKey = result.usageKey
	return true
}

// callAuthorizer invokes the authorizer function. On failure it has already
// answered the request.
func (inv *invocation) callAuthorizer(a doc, values []string) (authResult, error) {
	fail := func(typ, msg string) (authResult, error) {
		inv.fail(typ, msg)
		return authResult{}, fmt.Errorf("%s", typ)
	}
	arn := lambdaARNFromURI(inv.expandVars(str(a, "authorizerUri")))
	if arn == "" {
		log.Printf("apigateway: the authorizer %s on %s has no Lambda ARN in its authorizerUri", str(a, "name"), inv.apiID)
		return fail("AUTHORIZER_CONFIGURATION_ERROR", "")
	}
	lambda := inv.s.lambda()
	if lambda == nil {
		log.Printf("apigateway: the authorizer %s needs Lambda, which isn't running in this aws-local", str(a, "name"))
		return fail("AUTHORIZER_CONFIGURATION_ERROR", "")
	}
	var event doc
	if str(a, "type") == "TOKEN" {
		event = doc{"type": "TOKEN", "methodArn": inv.methodARN(), "authorizationToken": values[0]}
	} else {
		event = inv.proxyEvent()
		delete(event, "body")
		delete(event, "isBase64Encoded")
		event["type"] = "REQUEST"
		event["methodArn"] = inv.methodARN()
	}
	payload, _ := json.Marshal(event)
	out, fnErr, err := lambda.Invoke(inv.r.Context(), arn, payload)
	if err != nil {
		log.Printf("apigateway: invoke authorizer %s: %v", arn, err)
		return fail("AUTHORIZER_CONFIGURATION_ERROR", "")
	}
	var resp doc
	if fnErr != "" {
		_ = json.Unmarshal(out, &resp)
		if str(resp, "errorMessage") == "Unauthorized" {
			return fail("UNAUTHORIZED", "")
		}
		return fail("AUTHORIZER_FAILURE", "")
	}
	if err := json.Unmarshal(out, &resp); err != nil || resp["policyDocument"] == nil {
		log.Printf("apigateway: authorizer %s returned something other than a policy: %s", arn, out)
		return fail("AUTHORIZER_CONFIGURATION_ERROR", "")
	}
	ctx := doc{}
	for k, v := range obj(resp, "context") {
		switch v.(type) {
		case string, float64, bool:
			ctx[k] = v
		default:
			log.Printf("apigateway: authorizer %s returned a context value %q that isn't a string, number or boolean", arn, k)
			return fail("AUTHORIZER_CONFIGURATION_ERROR", "")
		}
	}
	return authResult{policy: resp["policyDocument"], context: ctx, principalID: str(resp, "principalId"), usageKey: str(resp, "usageIdentifierKey")}, nil
}

var lambdaURI = regexp.MustCompile(`:lambda:path/[0-9-]+/functions/(arn:[^/]+(?:/[^/]+)*?)/invocations`)

// lambdaARNFromURI is the function in an integration or authorizer URI:
// arn:aws:apigateway:REGION:lambda:path/2015-03-31/functions/ARN/invocations.
func lambdaARNFromURI(uri string) string {
	m := lambdaURI.FindStringSubmatch(uri)
	if m == nil {
		return ""
	}
	return m[1]
}

// expandVars replaces ${stageVariables.name} in a URI.
func (inv *invocation) expandVars(s string) string {
	return stageVarPattern.ReplaceAllStringFunc(s, func(m string) string {
		return inv.stageVars[stageVarPattern.FindStringSubmatch(m)[1]]
	})
}

var stageVarPattern = regexp.MustCompile(`\$\{stageVariables\.([A-Za-z0-9_-]+)\}`)

func (inv *invocation) authorizeCognito(a doc) bool {
	values, ok := inv.identityValues(a)
	if !ok {
		inv.fail("UNAUTHORIZED", "")
		return false
	}
	token := values[0]
	if len(token) > 7 && strings.EqualFold(token[:7], "bearer ") {
		token = token[7:]
	}
	verifier := inv.s.cognitoVerifier()
	if verifier == nil {
		log.Printf("apigateway: %s %s on %s/%s needs a Cognito user pool authorizer, but Cognito isn't available in this aws-local", inv.httpMethod, inv.path, inv.apiID, inv.stageName)
		inv.fail("AUTHORIZER_CONFIGURATION_ERROR", "")
		return false
	}
	var claims map[string]any
	for _, pool := range strList(a, "providerARNs") {
		c, err := verifier.VerifyToken(inv.r.Context(), pool, token)
		if err == nil {
			claims = c
			break
		}
	}
	if claims == nil {
		inv.fail("UNAUTHORIZED", "")
		return false
	}
	if !cognitoClaimsOK(claims, strList(inv.method, "authorizationScopes")) {
		inv.fail("UNAUTHORIZED", "")
		return false
	}
	inv.claims = doc{}
	for k, v := range claims {
		inv.claims[k] = claimString(v)
	}
	return true
}

// cognitoClaimsOK applies what API Gateway checks of a verified token: an ID
// token (with aud) when the method asks for no scopes, an access token (with
// client_id) carrying one of them when it does.
func cognitoClaimsOK(claims map[string]any, scopes []string) bool {
	use, _ := claims["token_use"].(string)
	if len(scopes) == 0 {
		aud, _ := claims["aud"].(string)
		return use == "id" && aud != ""
	}
	client, _ := claims["client_id"].(string)
	if use != "access" || client == "" {
		return false
	}
	have, _ := claims["scope"].(string)
	for _, s := range strings.Fields(have) {
		for _, want := range scopes {
			if s == want {
				return true
			}
		}
	}
	return false
}

// claimString is how API Gateway shows a claim in $context.authorizer.claims:
// every value as text, and a list as [a b].
func claimString(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case float64:
		if v == float64(int64(v)) {
			return fmt.Sprint(int64(v))
		}
		return fmt.Sprint(v)
	case []any:
		parts := make([]string, len(v))
		for i, x := range v {
			parts[i] = claimString(x)
		}
		return "[" + strings.Join(parts, " ") + "]"
	}
	return fmt.Sprint(v)
}

// ---- API keys and throttling ----

// checkKey enforces apiKeyRequired: the key must be enabled and in a usage
// plan for this stage, whose throttle and quota then apply.
func (inv *invocation) checkKey() bool {
	if !boolean(inv.method, "apiKeyRequired") {
		return true
	}
	value := inv.r.Header.Get("X-Api-Key")
	if str(inv.snap.api, "apiKeySource") == "AUTHORIZER" {
		value = inv.usageKey
	}
	if value == "" {
		inv.fail("INVALID_API_KEY", "")
		return false
	}
	var data string
	err := inv.st.db.QueryRow(`SELECT data FROM apigw WHERE region=? AND kind='apikey' AND json_extract(data,'$.value')=?`, inv.loc.region, value).Scan(&data)
	var key doc
	if err != nil || json.Unmarshal([]byte(data), &key) != nil || !boolean(key, "enabled") {
		inv.fail("INVALID_API_KEY", "")
		return false
	}
	rows, err := inv.st.db.Query(`SELECT owner FROM apigw WHERE region=? AND kind='usageplankey' AND id=? ORDER BY rowid`, inv.loc.region, str(key, "id"))
	if err != nil {
		log.Printf("apigateway: look up usage plans of key %s: %v", str(key, "id"), err)
		inv.fail("API_CONFIGURATION_ERROR", "")
		return false
	}
	var planIDs []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			planIDs = append(planIDs, id)
		}
	}
	rows.Close()
	sort.Strings(planIDs)
	for _, id := range planIDs {
		plan, err := inv.st.get("usageplan", "", id)
		if err != nil || !planCovers(plan, inv.apiID, inv.stageName) {
			continue
		}
		inv.identity["apiKey"], inv.identity["apiKeyId"] = value, str(key, "id")
		offset := int64(num(obj(plan, "quota"), "offset"))
		seed := func(window time.Time) int64 { return inv.st.quotaUsed(id, str(key, "id"), window, offset) }
		switch inv.s.usage.admitSeeded(inv.s.now(), id, str(key, "id"), obj(plan, "throttle"), obj(plan, "quota"), seed) {
		case usageThrottled:
			inv.fail("THROTTLED", "")
			return false
		case usageOverQuota:
			inv.fail("QUOTA_EXCEEDED", "")
			return false
		}
		if err := inv.st.addUsage(id, str(key, "id"), inv.s.now()); err != nil {
			log.Printf("apigateway: count usage of key %s: %v", str(key, "id"), err)
		}
		return true
	}
	inv.fail("INVALID_API_KEY", "")
	return false
}

func planCovers(plan doc, apiID, stage string) bool {
	for _, s := range listOf(plan["apiStages"]) {
		s, _ := s.(map[string]any)
		if str(s, "apiId") == apiID && str(s, "stage") == stage {
			return true
		}
	}
	return false
}

// throttle applies the stage's method settings: the rate and burst limits of
// the method, or of every method.
func (inv *invocation) throttle() bool {
	settings := obj(inv.stage, "methodSettings")
	for _, key := range []string{strings.TrimPrefix(inv.resource.Path, "/") + "/" + inv.httpMethod, strings.TrimPrefix(inv.resource.Path, "/") + "/" + str(inv.method, "httpMethod"), "*/*"} {
		s := obj(settings, key)
		if s == nil {
			continue
		}
		rate, burst := num(s, "throttlingRateLimit"), int(num(s, "throttlingBurstLimit"))
		if rate < 0 && burst < 0 {
			continue
		}
		id := "stage:" + inv.apiID + "/" + inv.stageName + "/" + key
		if inv.s.usage.admit(inv.s.now(), id, "", doc{"rateLimit": max(rate, 0), "burstLimit": float64(max(burst, 0))}, nil) != usageOK {
			inv.fail("THROTTLED", "")
			return false
		}
		return true
	}
	return true
}

// ---- request validation ----

func (inv *invocation) validate() bool {
	id := str(inv.method, "requestValidatorId")
	if id == "" {
		return true
	}
	v := obj(obj(inv.snap.api, "_validators"), id)
	if v == nil {
		return true
	}
	if boolean(v, "validateRequestParameters") {
		var missing []string
		params := obj(inv.method, "requestParameters")
		for _, name := range sortedKeys(params) {
			if params[name] != true {
				continue
			}
			if val, ok := inv.methodRequestValue(name); !ok || val == "" && !strings.HasPrefix(name, "method.request.path.") {
				missing = append(missing, strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(name, "method.request."), "querystring."), "header."))
			}
		}
		if len(missing) > 0 {
			inv.fail("BAD_REQUEST_PARAMETERS", "Missing required request parameters: ["+strings.Join(missing, ", ")+"]")
			return false
		}
	}
	if boolean(v, "validateRequestBody") {
		ct := mediaType(inv.r.Header.Get("Content-Type"))
		if ct == "" {
			ct = "application/json"
		}
		modelName := str(obj(inv.method, "requestModels"), ct)
		if modelName == "" {
			return true
		}
		model := obj(obj(inv.snap.api, "_models"), modelName)
		if model == nil || str(model, "schema") == "" {
			return true
		}
		var schema, value any
		if err := json.Unmarshal([]byte(str(model, "schema")), &schema); err != nil {
			log.Printf("apigateway: the model %s on %s has a schema that isn't JSON: %v", modelName, inv.apiID, err)
			inv.fail("API_CONFIGURATION_ERROR", "")
			return false
		}
		if err := json.Unmarshal(inv.body, &value); err != nil {
			inv.fail("BAD_REQUEST_BODY", "Invalid request body")
			return false
		}
		resolve := func(ref string) (any, bool) {
			name := ref[strings.LastIndex(ref, "/")+1:]
			m := obj(obj(inv.snap.api, "_models"), name)
			if m == nil {
				return nil, false
			}
			var s any
			return s, json.Unmarshal([]byte(str(m, "schema")), &s) == nil
		}
		if err := validateSchema(schema, value, schema, resolve); err != nil {
			log.Printf("apigateway: request body rejected by model %s: %v", modelName, err)
			inv.fail("BAD_REQUEST_BODY", "Invalid request body")
			return false
		}
	}
	return true
}

var _ = http.StatusOK

func (s *Service) cognitoVerifier() awslocal.TokenVerifier {
	if s.opts.Verifier == nil {
		return nil
	}
	return s.opts.Verifier()
}
