package apigateway

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func validateHTTPAuthorizer(auth doc) error {
	sources := strList(auth, "identitySource")
	switch str(auth, "authorizerType") {
	case "JWT":
		cfg := obj(auth, "jwtConfiguration")
		issuer, err := url.Parse(str(cfg, "issuer"))
		if len(sources) != 1 || (!strings.HasPrefix(sources[0], "$request.header.") && !strings.HasPrefix(sources[0], "$request.querystring.")) {
			return badRequest("JWT authorizers require a single header or query string identity source")
		}
		if err != nil || !httpIssuerURL(issuer) || len(strList(cfg, "audience")) == 0 {
			return badRequest("JWT authorizers require an issuer and audience")
		}
	case "REQUEST":
		version := str(auth, "authorizerPayloadFormatVersion")
		if version != "1.0" && version != "2.0" {
			return badRequest("Invalid authorizer payload format version specified. Valid values are 1.0 and 2.0")
		}
		if boolean(auth, "enableSimpleResponses") && version != "2.0" {
			return badRequest("Simple responses require authorizer payload format version 2.0")
		}
		if httpLambdaARN(str(auth, "authorizerUri")) == "" {
			return badRequest("Invalid authorizer URI")
		}
		ttl := num(auth, "authorizerResultTtlInSeconds")
		if ttl < 0 || ttl > 3600 || (ttl > 0 && len(sources) == 0) {
			return badRequest("Invalid authorizer caching configuration")
		}
	default:
		return badRequest("Invalid authorizer type")
	}
	return nil
}

func (inv *httpInvocation) authorizeHTTP(snapshot doc) int {
	typ := str(inv.route, "authorizationType")
	switch typ {
	case "", "NONE":
		return 0
	case "AWS_IAM":
		if _, ok := protocol.SigningScope(inv.r); !ok {
			return 403
		}
		return 0
	}
	auth := obj(obj(snapshot, "_authorizers"), str(inv.route, "authorizerId"))
	if auth == nil {
		return 500
	}
	sources := strList(auth, "identitySource")
	values := make([]string, 0, len(sources))
	for _, source := range sources {
		value := inv.httpExpression(source, nil)
		if value == "" {
			return 401
		}
		values = append(values, value)
	}
	switch typ {
	case "JWT":
		if len(values) != 1 || str(auth, "authorizerType") != "JWT" {
			return 500
		}
		return inv.authorizeJWT(auth, values[0])
	case "CUSTOM":
		if str(auth, "authorizerType") != "REQUEST" {
			return 500
		}
		return inv.authorizeHTTPRequest(auth, values)
	default:
		return 500
	}
}

func (inv *httpInvocation) authorizeHTTPRequest(auth doc, values []string) int {
	keyData, _ := json.Marshal(values)
	key := strings.Join([]string{inv.apiID, inv.stageName, inv.deploymentID, str(auth, "authorizerId"), string(keyData)}, "|")
	ttl := time.Duration(num(auth, "authorizerResultTtlInSeconds")) * time.Second
	result, cached := inv.s.httpAuth.get(key, inv.s.now())
	arn := httpMethodARN(inv.loc, inv.apiID, inv.stageName, inv.r.Method, inv.r.URL.Path)
	if !cached {
		version := str(auth, "authorizerPayloadFormatVersion")
		var event doc
		_ = json.Unmarshal(inv.event(inv.r, nil, version, nil), &event)
		delete(event, "body")
		delete(event, "isBase64Encoded")
		event["type"] = "REQUEST"
		if version == "1.0" {
			event["methodArn"] = arn
			event["identitySource"] = strings.Join(values, ",")
			event["authorizationToken"] = event["identitySource"]
		} else {
			event["routeArn"] = arn
			event["identitySource"] = values
		}
		payload, _ := json.Marshal(event)
		out, fnErr, err := inv.s.invokeHTTPFunction(inv.r.Context(), httpLambdaARN(inv.expandHTTPStageVariables(str(auth, "authorizerUri"))), payload)
		if err != nil {
			return 500
		}
		var response doc
		if json.Unmarshal(out, &response) != nil {
			return 500
		}
		if fnErr != "" {
			if str(response, "errorMessage") == "Unauthorized" {
				return 401
			}
			return 500
		}
		result = authResult{context: obj(response, "context"), policy: response["policyDocument"], principalID: str(response, "principalId")}
		if allowed, ok := response["isAuthorized"].(bool); ok && boolean(auth, "enableSimpleResponses") {
			result.simple = &allowed
		}
		if result.simple == nil && (result.policy == nil || result.principalID == "") {
			return 500
		}
		if ttl > 0 {
			result.expires = inv.s.now().Add(ttl)
			inv.s.httpAuth.put(key, result)
		}
	}
	if result.simple != nil {
		if !*result.simple {
			return 403
		}
	} else if evaluatePolicy(result.policy, arn) != verdictAllow {
		return 403
	}
	ctx := clone(result.context)
	if result.principalID != "" {
		ctx["principalId"] = result.principalID
	}
	inv.authorizer = doc{"lambda": ctx}
	return 0
}

func (inv *httpInvocation) authorizeJWT(auth doc, token string) int {
	cfg := obj(auth, "jwtConfiguration")
	issuer := str(cfg, "issuer")
	if len(token) > 7 && strings.EqualFold(token[:7], "bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	claims, err := inv.verifyHTTPJWT(issuer, token)
	if err != nil || !validHTTPAudience(claims, strList(cfg, "audience")) {
		inv.w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		return 401
	}
	scopes := strings.Fields(str(claims, "scope"))
	scopes = append(scopes, strings.Fields(str(claims, "scp"))...)
	scopes = append(scopes, strList(claims, "scp")...)
	if required := strList(inv.route, "authorizationScopes"); len(required) > 0 &&
		!slices.ContainsFunc(required, func(scope string) bool { return slices.Contains(scopes, scope) }) {
		inv.w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
		return 403
	}
	claimTexts := doc{}
	for k, v := range claims {
		claimTexts[k] = claimString(v)
	}
	if scopes == nil {
		scopes = []string{}
	}
	inv.authorizer = doc{"jwt": doc{"claims": claimTexts, "scopes": scopes}}
	return 0
}

func validHTTPAudience(claims doc, audience []string) bool {
	value, ok := claims["aud"]
	if !ok {
		value = claims["client_id"]
	}
	switch value := value.(type) {
	case string:
		return slices.Contains(audience, value)
	case []any:
		for _, candidate := range value {
			if name, ok := candidate.(string); ok && slices.Contains(audience, name) {
				return true
			}
		}
	}
	return false
}

func httpIssuerURL(u *url.URL) bool {
	return u != nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil && u.Fragment == ""
}

func (inv *httpInvocation) verifyHTTPJWT(issuer, token string) (doc, error) {
	u, err := url.Parse(issuer)
	if err != nil || !httpIssuerURL(u) {
		return nil, fmt.Errorf("invalid issuer")
	}
	parser := jwt.NewParser(jwt.WithValidMethods([]string{"RS256", "RS384", "RS512"}), jwt.WithIssuer(issuer),
		jwt.WithTimeFunc(inv.s.now), jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	poolID := strings.TrimPrefix(u.Path, "/")
	poolRegion, _, hasPool := strings.Cut(poolID, "_")
	endpoint := ""
	if inv.s.opts.Endpoint != nil {
		endpoint = strings.TrimSuffix(inv.s.opts.Endpoint(), "/")
	}
	if endpoint == "" {
		endpoint = fmt.Sprintf("http://localhost:%d", awslocal.DefaultPort)
	}
	localIssuer := endpoint + "/" + poolID
	cognitoIssuer := "https://cognito-idp." + poolRegion + ".amazonaws.com/" + poolID
	if hasPool && !strings.Contains(poolID, "/") && (issuer == localIssuer || issuer == cognitoIssuer) {
		poolARN := fmt.Sprintf("arn:aws:cognito-idp:%s:%s:userpool/%s", poolRegion, inv.loc.account, poolID)
		verifier := inv.s.cognitoVerifier()
		if verifier == nil {
			return nil, fmt.Errorf("Cognito isn't available in this aws-local")
		}
		claims, err := verifier.VerifyToken(inv.r.Context(), poolARN, token)
		if err != nil {
			return nil, err
		}
		// CloudFormation exposes the AWS-form provider URL, while local Cognito
		// signs tokens with the local issuer for the same verified pool.
		expectedIssuer := issuer
		if issuer == cognitoIssuer && claims["iss"] == localIssuer {
			expectedIssuer = localIssuer
		}
		validator := jwt.NewValidator(jwt.WithIssuer(expectedIssuer), jwt.WithTimeFunc(inv.s.now), jwt.WithExpirationRequired(), jwt.WithIssuedAt())
		if err := validator.Validate(jwt.MapClaims(claims)); err != nil {
			return nil, err
		}
		return claims, nil
	}
	claims := jwt.MapClaims{}
	_, err = parser.ParseWithClaims(token, claims, func(token *jwt.Token) (any, error) {
		kid, _ := token.Header["kid"].(string)
		if kid == "" {
			return nil, fmt.Errorf("missing JWT key ID")
		}
		return inv.s.httpJWTKey(inv.r.Context(), issuer, kid)
	})
	return doc(claims), err
}

type httpKeySet struct {
	keys    map[string]*rsa.PublicKey
	expires time.Time
}

func (s *Service) httpJWTKey(ctx context.Context, issuer, kid string) (*rsa.PublicKey, error) {
	s.jwksMu.Lock()
	set := s.jwks[issuer]
	s.jwksMu.Unlock()
	if s.now().Before(set.expires) && set.keys[kid] != nil {
		return set.keys[kid], nil
	}
	ctx, cancel := s.httpTimeout(ctx, nil)
	defer cancel()
	base := strings.TrimSuffix(issuer, "/")
	discovery := struct {
		JWKS   string `json:"jwks_uri"`
		Issuer string `json:"issuer"`
	}{}
	jwks := base + "/.well-known/jwks.json"
	status, err := s.fetchHTTPJSON(ctx, base+"/.well-known/openid-configuration", &discovery)
	switch {
	case err == nil:
		if discovery.Issuer != "" && discovery.Issuer != issuer {
			return nil, fmt.Errorf("issuer metadata mismatch")
		}
		jwks = discovery.JWKS
	case status != http.StatusNotFound:
		return nil, err
	}
	u, err := url.Parse(jwks)
	if err != nil || !httpIssuerURL(u) {
		return nil, fmt.Errorf("invalid JWKS URI")
	}
	var data struct {
		Keys []struct{ Kid, Kty, Use, N, E string }
	}
	if _, err := s.fetchHTTPJSON(ctx, jwks, &data); err != nil {
		return nil, err
	}
	set = httpKeySet{keys: map[string]*rsa.PublicKey{}, expires: s.now().Add(2 * time.Hour)}
	for _, k := range data.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") || k.Kid == "" {
			continue
		}
		n, nErr := base64.RawURLEncoding.DecodeString(k.N)
		e, eErr := base64.RawURLEncoding.DecodeString(k.E)
		exponent := new(big.Int).SetBytes(e)
		if nErr != nil || eErr != nil || len(n) == 0 || !exponent.IsInt64() || exponent.Int64() < 3 || exponent.Int64() > (1<<31)-1 {
			continue
		}
		set.keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exponent.Int64())}
	}
	s.jwksMu.Lock()
	if s.jwks == nil {
		s.jwks = map[string]httpKeySet{}
	}
	s.jwks[issuer] = set
	s.jwksMu.Unlock()
	if key := set.keys[kid]; key != nil {
		return key, nil
	}
	return nil, fmt.Errorf("JWT signing key unavailable")
}

func (s *Service) fetchHTTPJSON(ctx context.Context, address string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", address, nil)
	if err != nil {
		return 0, err
	}
	res, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, fmt.Errorf("issuer returned HTTP %d", res.StatusCode)
	}
	return res.StatusCode, json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
}
