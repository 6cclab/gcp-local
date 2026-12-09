package sts

import (
	"context"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) webIdentityTrust(ctx context.Context, in *assumeRoleWithWebIdentityInput) (TrustRequest, string, string, string, error) {
	account, _, ok := ParseRoleArn(in.RoleArn)
	if !ok {
		return TrustRequest{}, "", "", "", protocol.Invalid("Invalid role ARN: %s", in.RoleArn)
	}
	claims, provider, err := s.verifyWebIdentity(ctx, account, in.WebIdentityToken)
	if err != nil {
		return TrustRequest{}, "", "", "", err
	}
	issuer, _ := claims.GetIssuer()
	subject, _ := claims.GetSubject()
	principal := awslocal.MakeARN("iam", "", account, "oidc-provider/"+provider)
	if issuer == cognitoIdentityIssuer {
		principal = cognitoIdentityIssuer
	}
	request := TrustRequest{Action: "sts:AssumeRoleWithWebIdentity", RoleARN: in.RoleArn,
		Principal: principal, PrincipalType: "Federated", Context: map[string][]string{}}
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
	if azp, ok := claims["azp"].(string); ok && azp != "" && issuer != cognitoIdentityIssuer {
		request.Context[provider+":oaud"] = audience
		audience = []string{azp}
		request.Context[provider+":aud"] = audience
	}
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

// IssueIdentityCenterCredentials exchanges an assignment validated by the local
// Identity Center portal for role credentials.
func (s *Service) IssueIdentityCenterCredentials(ctx context.Context, roleARN, account, session string, duration int) (Credentials, error) {
	if s.trust != nil {
		req := TrustRequest{Action: "sts:AssumeRoleWithSAML", RoleARN: roleARN,
			Principal: "arn:aws:iam::" + account + ":saml-provider/AWSSSO_aws-local", PrincipalType: "Federated",
			Context: map[string][]string{"SAML:aud": {"https://signin.aws.amazon.com/saml"}}}
		if err := s.trust(ctx, req); err != nil {
			return Credentials{}, err
		}
	}
	_, credentials, err := s.assume(ctx, roleARN, session, duration, awslocal.Session{})
	return credentials, err
}
