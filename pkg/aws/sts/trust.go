package sts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
)

func webIdentityTrust(in *assumeRoleWithWebIdentityInput) (TrustRequest, string, string, string, error) {
	var claims map[string]any
	fields := strings.Split(in.WebIdentityToken, ".")
	if len(fields) == 3 {
		data, err := base64.RawURLEncoding.DecodeString(fields[1])
		if err == nil {
			json.Unmarshal(data, &claims)
		}
	}
	issuer, _ := claims["iss"].(string)
	subject, _ := claims["sub"].(string)
	if issuer == "" || subject == "" {
		return TrustRequest{}, "", "", "", protocol.Errorf(400, "InvalidIdentityToken", "The web identity token is invalid.")
	}
	provider := strings.TrimPrefix(issuer, "https://")
	account, _, _ := ParseRoleArn(in.RoleArn)
	request := TrustRequest{Action: "sts:AssumeRoleWithWebIdentity", RoleARN: in.RoleArn,
		Principal: awslocal.MakeARN("iam", "", account, "oidc-provider/"+provider), PrincipalType: "Federated", Context: map[string][]string{}}
	for key, value := range claims {
		switch v := value.(type) {
		case string:
			request.Context[provider+":"+key] = []string{v}
		case []any:
			for _, item := range v {
				if text, ok := item.(string); ok {
					request.Context[provider+":"+key] = append(request.Context[provider+":"+key], text)
				}
			}
		}
	}
	audience := request.Context[provider+":aud"]
	return request, subject, issuer, strings.Join(audience, ","), nil
}

// IssueServiceRoleCredentials makes a role session after checking the service's trust.
func (s *Service) IssueServiceRoleCredentials(ctx context.Context, role, service, source, account string) (Credentials, error) {
	if s.trust != nil {
		request := TrustRequest{Action: "sts:AssumeRole", RoleARN: role, Principal: service, PrincipalType: "Service",
			Context: map[string][]string{"aws:SourceArn": {source}, "aws:SourceAccount": {account}}}
		if err := s.trust(ctx, request); err != nil {
			return Credentials{}, err
		}
	}
	s.serviceSessionsMu.Lock()
	defer s.serviceSessionsMu.Unlock()
	key := [4]string{role, service, source, account}
	if active := s.serviceSessions[key]; s.now().Add(15 * time.Minute).Before(active.Expiration.Time) {
		return active, nil
	}
	_, credentials, err := s.assume(ctx, role, "aws-local", int(time.Hour/time.Second), awslocal.Session{})
	if err == nil {
		if s.serviceSessions == nil {
			s.serviceSessions = make(map[[4]string]Credentials)
		}
		s.serviceSessions[key] = credentials
	}
	return credentials, err
}

type cognitoTrustKey struct{}

// WithCognitoIdentity carries a validated identity pool identity to STS.
func WithCognitoIdentity(ctx context.Context, pool, identity string, authenticated bool) context.Context {
	method := "unauthenticated"
	if authenticated {
		method = "authenticated"
	}
	return context.WithValue(ctx, cognitoTrustKey{}, map[string][]string{
		"cognito-identity.amazonaws.com:aud": {pool},
		"cognito-identity.amazonaws.com:sub": {identity},
		"cognito-identity.amazonaws.com:amr": {method},
	})
}
