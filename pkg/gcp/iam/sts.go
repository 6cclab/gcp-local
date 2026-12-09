package iam

// The Security Token Service's token exchange (RFC 8693), POST /v1/token:
// an external identity's token goes in, a federated access token comes out.
// The token is verified against the workload identity pool provider named
// by the audience:
//
//   - OIDC: a JWT signed by the provider's issuer. Its keys are the
//     provider's jwks_json, or the JWKS the issuer's
//     /.well-known/openid-configuration points at, fetched over HTTP (local
//     and private addresses are allowed, unlike Google's).
//   - AWS: the signed GetCallerIdentity request client libraries build. gcp-local
//     never calls AWS. It sends the request to the address given with
//     SetAWSEndpoint (aws-local's), which checks the signature and says who
//     the caller is. With no address set, AWS exchanges are refused.
//
// The result is an access token for the principal:// identity the provider's
// attribute mapping gives the token, usable in IAM policies as that
// principal or through the principalSet:// of its pool, groups and
// attributes.

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

const (
	grantTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	tokenTypeAccess    = "urn:ietf:params:oauth:token-type:access_token"
	tokenTypeJWT       = "urn:ietf:params:oauth:token-type:jwt"
	tokenTypeID        = "urn:ietf:params:oauth:token-type:id_token"
	tokenTypeAWS       = "urn:ietf:params:aws:token-type:aws4_request"
)

// SetAWSEndpoint sets the address AWS-signed exchange requests go to, the
// STS of aws-local, which verifies their signature. Empty (the default)
// refuses them. gcp-local never sends them to AWS itself.
func (s *Service) SetAWSEndpoint(endpoint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.awsEndpoint = strings.TrimRight(endpoint, "/")
}

// SetHTTPClient sets the client used to fetch an OIDC issuer's keys and to
// reach aws-local. Nil means a client with a 10 second timeout.
func (s *Service) SetHTTPClient(c *http.Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.httpClient = c
}

func (s *Service) client() *http.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.httpClient != nil {
		return s.httpClient
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// stsError is an RFC 6749 error response.
type stsError struct {
	code        int
	err         string
	description string
}

func (e *stsError) Error() string { return e.description }

func invalidGrant(format string, args ...any) *stsError {
	return &stsError{http.StatusBadRequest, "invalid_grant", fmt.Sprintf(format, args...)}
}

func invalidRequest(format string, args ...any) *stsError {
	return &stsError{http.StatusBadRequest, "invalid_request", fmt.Sprintf(format, args...)}
}

// STSHandler serves the token exchange at POST /v1/token (mount it at /sts
// on the gateway) and issues federated tokens through tokens.
func (s *Service) STSHandler(tokens *iamcheck.Tokens) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail := func(e *stsError) {
			writeJSON(w, e.code, map[string]string{"error": e.err, "error_description": e.description})
		}
		if r.Method != http.MethodPost || strings.TrimSuffix(r.URL.Path, "/") != "/v1/token" {
			fail(&stsError{http.StatusNotFound, "not_found", "gcp-local's Security Token Service is POST /v1/token."})
			return
		}
		params, err := readTokenParams(r)
		if err != nil {
			fail(invalidRequest("Couldn't read the request body: %v.", err))
			return
		}
		member, also, err := s.exchange(r.Context(), params)
		if err != nil {
			var se *stsError
			if errors.As(err, &se) {
				fail(se)
			} else {
				fail(&stsError{http.StatusInternalServerError, "server_error", err.Error()})
			}
			return
		}
		token, _, err := tokens.IssueFederated(member, also, iamcheck.TokenLifetime)
		if err != nil {
			fail(&stsError{http.StatusInternalServerError, "server_error", err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": token, "issued_token_type": tokenTypeAccess, "token_type": "Bearer",
			"expires_in": int(iamcheck.TokenLifetime.Seconds()),
		})
	})
}

// readTokenParams reads the exchange parameters, sent as a form or as JSON.
func readTokenParams(r *http.Request) (map[string]string, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	params := map[string]string{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		raw := map[string]any{}
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, err
		}
		for k, v := range raw {
			if str, ok := v.(string); ok {
				params[k] = str
			}
		}
		return params, nil
	}
	form, err := url.ParseQuery(string(data))
	if err != nil {
		return nil, err
	}
	for k := range form {
		params[k] = form.Get(k)
	}
	return params, nil
}

// audience is a parsed provider audience,
// //iam.googleapis.com/projects/N/locations/global/workloadIdentityPools/P/providers/PR.
type audience struct{ Project, Pool, Provider string }

func parseAudience(aud string) (audience, bool) {
	rest := strings.TrimPrefix(strings.TrimPrefix(aud, "https:"), "//iam.googleapis.com/")
	p, ok := parseWIFPath(rest)
	if !ok || p.Provider == "" || p.Verb != "" || p.Operation != "" {
		return audience{}, false
	}
	return audience{p.Project, p.Pool, p.Provider}, true
}

// exchange verifies the subject token and returns the principal it becomes.
func (s *Service) exchange(ctx context.Context, params map[string]string) (string, []string, error) {
	if g := params["grant_type"]; g != grantTokenExchange {
		return "", nil, invalidRequest("gcp-local's token exchange takes grant_type %s, got %q.", grantTokenExchange, g)
	}
	if t := params["requested_token_type"]; t != "" && t != tokenTypeAccess {
		return "", nil, invalidRequest("gcp-local issues access tokens only (%s), not %q.", tokenTypeAccess, t)
	}
	subject, subjectType := params["subject_token"], params["subject_token_type"]
	if subject == "" || subjectType == "" {
		return "", nil, invalidRequest("subject_token and subject_token_type are required.")
	}
	aud, ok := parseAudience(params["audience"])
	if !ok {
		return "", nil, invalidRequest("The audience must name a workload identity pool provider: //iam.googleapis.com/projects/PROJECT_NUMBER/locations/global/workloadIdentityPools/POOL/providers/PROVIDER.")
	}

	s.mu.Lock()
	project, found := gcplocal.ResolveProject(s.stateDir, aud.Project)
	var pool *wifPool
	var prov *wifProvider
	var werr *wifError
	if found {
		pdb, err := s.db(project)
		if err != nil {
			s.mu.Unlock()
			return "", nil, err
		}
		path := wifPath{Pool: aud.Pool, Provider: aud.Provider}
		if pool, werr = s.loadPool(pdb, path.poolName(project)); werr == nil {
			prov, werr = s.loadProvider(pdb, path.providerName(project))
		}
	}
	s.mu.Unlock()
	if !found || werr != nil || pool.State != "ACTIVE" || prov.State != "ACTIVE" {
		return "", nil, invalidGrant("The workload identity pool provider %s doesn't exist.", params["audience"])
	}
	if pool.Disabled || prov.Disabled {
		return "", nil, invalidGrant("The workload identity pool or its provider is disabled.")
	}

	var assertion map[string]any
	var err error
	switch {
	case prov.Oidc != nil:
		if subjectType != tokenTypeJWT && subjectType != tokenTypeID {
			return "", nil, invalidRequest("An OIDC provider takes subject_token_type %s, got %q.", tokenTypeJWT, subjectType)
		}
		assertion, err = s.verifyOIDC(ctx, prov.Oidc, subject, "https://iam.googleapis.com/"+present(wifPath{Pool: aud.Pool, Provider: aud.Provider}.providerName(project), project))
	case prov.Aws != nil:
		if subjectType != tokenTypeAWS {
			return "", nil, invalidRequest("An AWS provider takes subject_token_type %s, got %q.", tokenTypeAWS, subjectType)
		}
		assertion, err = s.verifyAWS(ctx, prov.Aws, subject, params["audience"])
	default:
		return "", nil, invalidRequest("gcp-local stores SAML and X.509 providers but doesn't exchange tokens for them.")
	}
	if err != nil {
		return "", nil, invalidGrant("%v", err)
	}
	mapping := prov.AttributeMapping
	if len(mapping) == 0 {
		mapping = defaultMapping(prov.Oidc != nil)
	}
	mapped, err := MapAttributes(mapping, assertion)
	if err != nil {
		return "", nil, invalidGrant("%v.", err)
	}
	if !CheckCondition(prov.AttributeCondition, assertion, mapped) {
		return "", nil, invalidGrant("The token doesn't meet the provider's attribute condition: %s", prov.AttributeCondition)
	}
	member, also := PrincipalNames(gcplocal.ProjectNumber(project), aud.Pool, mapped)
	return member, also, nil
}

// ---- OIDC ----

func parseJWKS(data []byte) (*jose.JSONWebKeySet, error) {
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, err
	}
	if len(set.Keys) == 0 {
		return nil, errors.New("it has no keys")
	}
	return &set, nil
}

func (s *Service) getJSON(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	res, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d", u, res.StatusCode)
	}
	return data, nil
}

// issuerKeys returns the keys that verify an issuer's tokens.
func (s *Service) issuerKeys(ctx context.Context, o *wifOIDC) (*jose.JSONWebKeySet, error) {
	if o.JwksJSON != "" {
		return parseJWKS([]byte(o.JwksJSON))
	}
	disc, err := s.getJSON(ctx, strings.TrimRight(o.IssuerURI, "/")+"/.well-known/openid-configuration")
	if err != nil {
		return nil, fmt.Errorf("couldn't read the issuer's OpenID configuration: %v", err)
	}
	var doc struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.Unmarshal(disc, &doc); err != nil || doc.JWKSURI == "" {
		return nil, errors.New("the issuer's OpenID configuration has no jwks_uri")
	}
	keys, err := s.getJSON(ctx, doc.JWKSURI)
	if err != nil {
		return nil, fmt.Errorf("couldn't read the issuer's keys: %v", err)
	}
	return parseJWKS(keys)
}

// verifyOIDC checks a token against a provider's issuer and audiences and
// returns its claims.
func (s *Service) verifyOIDC(ctx context.Context, o *wifOIDC, token, defaultAudience string) (map[string]any, error) {
	tok, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256, jose.RS384, jose.RS512, jose.PS256, jose.ES256, jose.ES384, jose.ES512})
	if err != nil {
		return nil, errors.New("the subject token isn't a signed JWT")
	}
	set, err := s.issuerKeys(ctx, o)
	if err != nil {
		return nil, err
	}
	var key *jose.JSONWebKey
	if kid := tok.Headers[0].KeyID; kid != "" {
		if found := set.Key(kid); len(found) > 0 {
			key = &found[0]
		}
	} else if len(set.Keys) == 1 {
		key = &set.Keys[0]
	}
	if key == nil {
		return nil, errors.New("the issuer has no key for the token's kid")
	}
	var std jwt.Claims
	claims := map[string]any{}
	if err := tok.Claims(key, &std, &claims); err != nil {
		return nil, errors.New("the token's signature doesn't match the issuer's key")
	}
	audiences := o.AllowedAudiences
	if len(audiences) == 0 {
		audiences = []string{defaultAudience}
	}
	if err := std.ValidateWithLeeway(jwt.Expected{Issuer: o.IssuerURI, AnyAudience: audiences, Time: s.now()}, time.Minute); err != nil {
		switch {
		case errors.Is(err, jwt.ErrInvalidIssuer):
			return nil, fmt.Errorf("the token's issuer %q isn't the provider's, %q", std.Issuer, o.IssuerURI)
		case errors.Is(err, jwt.ErrInvalidAudience):
			return nil, fmt.Errorf("the token's audience %v isn't one the provider allows (%s)", []string(std.Audience), strings.Join(audiences, ", "))
		case errors.Is(err, jwt.ErrExpired):
			return nil, errors.New("the token has expired")
		}
		return nil, fmt.Errorf("the token isn't valid: %v", err)
	}
	return claims, nil
}

// ---- AWS ----

type awsHeader struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// verifyAWS has aws-local answer a signed GetCallerIdentity request and
// returns who it says the caller is, as the claims an attribute mapping reads
// (account, arn, userid).
func (s *Service) verifyAWS(ctx context.Context, a *wifAWS, token, wantAudience string) (map[string]any, error) {
	s.mu.Lock()
	endpoint := s.awsEndpoint
	s.mu.Unlock()
	if endpoint == "" {
		return nil, errors.New("gcp-local can't check an AWS identity: it never calls AWS, and no aws-local address is set. Point gcp-local at aws-local with AWS_ENDPOINT_URL (see the README)")
	}
	raw, err := url.QueryUnescape(token)
	if err != nil {
		return nil, errors.New("the subject token isn't a URL-encoded signed AWS request")
	}
	var signed struct {
		URL     string      `json:"url"`
		Method  string      `json:"method"`
		Headers []awsHeader `json:"headers"`
	}
	if err := json.Unmarshal([]byte(raw), &signed); err != nil {
		return nil, errors.New("the subject token isn't a signed AWS request")
	}
	u, err := url.Parse(signed.URL)
	if err != nil || !strings.HasPrefix(u.Host, "sts.") || !strings.HasSuffix(u.Host, ".amazonaws.com") {
		return nil, errors.New("the signed request must be a GetCallerIdentity call to sts.amazonaws.com or sts.REGION.amazonaws.com")
	}
	if signed.Method != http.MethodPost || u.Query().Get("Action") != "GetCallerIdentity" {
		return nil, errors.New("the signed request must be a POST of Action=GetCallerIdentity")
	}
	target, err := url.Parse(endpoint)
	if err != nil || strings.HasSuffix(strings.ToLower(target.Hostname()), "amazonaws.com") {
		return nil, errors.New("the AWS address gcp-local was given must be aws-local's, not AWS")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/?"+u.RawQuery, nil)
	if err != nil {
		return nil, err
	}
	audienceSigned := false
	for _, h := range signed.Headers {
		if strings.EqualFold(h.Key, "host") {
			req.Host = h.Value
			continue
		}
		if strings.EqualFold(h.Key, "x-goog-cloud-target-resource") {
			audienceSigned = h.Value == wantAudience
		}
		req.Header.Set(h.Key, h.Value)
	}
	if !audienceSigned {
		return nil, fmt.Errorf("the signed request must carry the header x-goog-cloud-target-resource: %s", wantAudience)
	}
	res, err := s.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("couldn't reach aws-local: %v", err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("aws-local refused the signed request (%d)", res.StatusCode)
	}
	var out struct {
		Result struct {
			Arn     string `xml:"Arn"`
			UserID  string `xml:"UserId"`
			Account string `xml:"Account"`
		} `xml:"GetCallerIdentityResult"`
	}
	if err := xml.Unmarshal(data, &out); err != nil || out.Result.Arn == "" {
		return nil, errors.New("aws-local's answer isn't a GetCallerIdentity response")
	}
	if out.Result.Account != a.AccountID {
		return nil, fmt.Errorf("the caller is in AWS account %s, not the provider's %s", out.Result.Account, a.AccountID)
	}
	return map[string]any{"account": out.Result.Account, "arn": out.Result.Arn, "userid": out.Result.UserID}, nil
}
