// Package sts emulates AWS STS (awsQuery). Every SDK and the Terraform
// provider ask GetCallerIdentity first; AssumeRole and its siblings issue
// session credentials that later requests act as: the role's account and an
// assumed-role identity. The stack can install an IAM trust authorizer.
package sts

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// XMLNS is STS's awsQuery namespace.
const XMLNS = "https://sts.amazonaws.com/doc/2011-06-15/"

// TrustRequest describes a role assumption and its additional permission checks.
type TrustRequest struct {
	Action, RoleARN, Principal, PrincipalType string
	Context                                   map[string][]string
}

type TrustAuthorizer func(context.Context, TrustRequest) error

// MFAVerifier checks a one-time code from the MFA device serial against the
// IAM user it's enabled for.
type MFAVerifier func(ctx context.Context, user, serial, code string) error

// RoleLookup returns an IAM role's id, if the role exists.
type RoleLookup func(ctx context.Context, account, roleName string) (roleID string, ok bool)

// Service is STS.
type Service struct {
	creds             *awslocal.Credentials
	roles             RoleLookup
	trust             TrustAuthorizer
	mfa               MFAVerifier
	webIdentity       webIdentityVerifier
	now               func() time.Time
	table             *protocol.Table
	serviceSessionsMu sync.Mutex
	serviceSessions   map[[4]string]Credentials
}

// New returns STS. roles may be nil; then assumed roles get a made-up id.
func New(creds *awslocal.Credentials, roles RoleLookup, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{creds: creds, roles: roles, now: now, table: protocol.NewTable("sts")}
	protocol.Register(s.table, "GetCallerIdentity", s.getCallerIdentity)
	protocol.Register(s.table, "AssumeRole", s.assumeRole)
	protocol.Register(s.table, "AssumeRoleWithWebIdentity", s.assumeRoleWithWebIdentity)
	protocol.Register(s.table, "AssumeRoleWithSAML", s.assumeRoleWithSAML)
	protocol.Register(s.table, "GetSessionToken", s.getSessionToken)
	protocol.Register(s.table, "GetFederationToken", s.getFederationToken)
	protocol.Register(s.table, "GetAccessKeyInfo", s.getAccessKeyInfo)
	return s
}

func (s *Service) SetTrustAuthorizer(authorize TrustAuthorizer) { s.trust = authorize }

// SetMFAVerifier makes SerialNumber and TokenCode count only when the code is
// right. Without one, STS takes any six-digit code, as it did before IAM kept
// devices.
func (s *Service) SetMFAVerifier(verify MFAVerifier) { s.mfa = verify }

// checkMFA verifies the serial number and code of an STS call, for the IAM
// user making it. It reports whether the call carried an MFA code.
func (s *Service) checkMFA(ctx context.Context, serial, code string) (bool, error) {
	if serial == "" && code == "" {
		return false, nil
	}
	if serial == "" || code == "" {
		return false, protocol.Invalid("SerialNumber and TokenCode must be given together.")
	}
	if len(code) != 6 || strings.Trim(code, "0123456789") != "" {
		return false, protocol.Invalid("TokenCode must be 6 digits.")
	}
	if s.mfa == nil {
		return true, nil
	}
	var user string
	if arn := protocol.CallerFrom(ctx).Arn; strings.Contains(arn, ":user/") {
		user = arn[strings.LastIndex(arn, "/")+1:]
	}
	return true, s.mfa(ctx, user, serial, code)
}

// Table is STS's operations.
func (s *Service) Table() *protocol.Table { return s.table }

// Handler serves STS over awsQuery.
func (s *Service) Handler() http.Handler { return protocol.QueryHandler(s.table, XMLNS) }

// UnsignedActions are the calls made without credentials.
var UnsignedActions = []string{"AssumeRoleWithWebIdentity", "AssumeRoleWithSAML"}

type Credentials struct {
	AccessKeyId     string        `json:"AccessKeyId"`
	SecretAccessKey string        `json:"SecretAccessKey"`
	SessionToken    string        `json:"SessionToken"`
	Expiration      protocol.Time `json:"Expiration"`
}

type AssumedRoleUser struct {
	AssumedRoleId string `json:"AssumedRoleId"`
	Arn           string `json:"Arn"`
}

type Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

type getCallerIdentityOutput struct {
	UserId  string `json:"UserId"`
	Account string `json:"Account"`
	Arn     string `json:"Arn"`
}

func (s *Service) getCallerIdentity(ctx context.Context, _ *struct{}) (*getCallerIdentityOutput, error) {
	c := protocol.CallerFrom(ctx)
	return &getCallerIdentityOutput{UserId: c.UserID, Account: c.Account, Arn: c.Arn}, nil
}

type assumeRoleInput struct {
	RoleArn         string `json:"RoleArn"`
	RoleSessionName string `json:"RoleSessionName"`
	DurationSeconds int    `json:"DurationSeconds"`
	Policy          string `json:"Policy"`
	PolicyArns      []struct {
		Arn string `json:"arn"`
	} `json:"PolicyArns"`
	Tags              []Tag    `json:"Tags"`
	TransitiveTagKeys []string `json:"TransitiveTagKeys"`
	ExternalId        string   `json:"ExternalId"`
	SerialNumber      string   `json:"SerialNumber"`
	TokenCode         string   `json:"TokenCode"`
	SourceIdentity    string   `json:"SourceIdentity"`
}

type assumeRoleOutput struct {
	Credentials      Credentials     `json:"Credentials"`
	AssumedRoleUser  AssumedRoleUser `json:"AssumedRoleUser"`
	PackedPolicySize int             `json:"PackedPolicySize"`
	SourceIdentity   string          `json:"SourceIdentity,omitempty"`
}

func (s *Service) assumeRole(ctx context.Context, in *assumeRoleInput) (*assumeRoleOutput, error) {
	session := awslocal.Session{SessionPolicy: in.Policy, Tags: map[string]string{}}
	withMFA, err := s.checkMFA(ctx, in.SerialNumber, in.TokenCode)
	if err != nil {
		return nil, err
	}
	for _, p := range in.PolicyArns {
		session.PolicyARNs = append(session.PolicyARNs, p.Arn)
	}
	trust := TrustRequest{Action: "sts:AssumeRole", RoleARN: in.RoleArn, Context: map[string][]string{
		"sts:RoleSessionName": {in.RoleSessionName},
	}}
	for _, tag := range in.Tags {
		session.Tags[tag.Key] = tag.Value
		trust.Context["aws:RequestTag/"+tag.Key] = []string{tag.Value}
		trust.Context["aws:TagKeys"] = append(trust.Context["aws:TagKeys"], tag.Key)
	}
	if withMFA {
		session.MFA, session.MFATime = true, s.now().Unix()
		trust.Context["aws:MultiFactorAuthPresent"] = []string{"true"}
		trust.Context["aws:MultiFactorAuthAge"] = []string{"0"}
	}
	if in.ExternalId != "" {
		trust.Context["sts:ExternalId"] = []string{in.ExternalId}
	}
	if in.SourceIdentity != "" {
		trust.Context["sts:SourceIdentity"] = []string{in.SourceIdentity}
	}
	if len(in.TransitiveTagKeys) != 0 {
		trust.Context["sts:TransitiveTagKeys"] = in.TransitiveTagKeys
	}
	if s.trust != nil {
		if err := s.trust(ctx, trust); err != nil {
			return nil, err
		}
		if len(in.Tags) > 0 {
			trust.Action = "sts:TagSession"
			if err := s.trust(ctx, trust); err != nil {
				return nil, err
			}
		}
		if in.SourceIdentity != "" {
			trust.Action = "sts:SetSourceIdentity"
			if err := s.trust(ctx, trust); err != nil {
				return nil, err
			}
		}
	}
	user, creds, err := s.assume(ctx, in.RoleArn, in.RoleSessionName, in.DurationSeconds, session)
	if err != nil {
		return nil, err
	}
	return &assumeRoleOutput{Credentials: creds, AssumedRoleUser: user, SourceIdentity: in.SourceIdentity}, nil
}

type assumeRoleWithWebIdentityInput struct {
	RoleArn          string `json:"RoleArn"`
	RoleSessionName  string `json:"RoleSessionName"`
	WebIdentityToken string `json:"WebIdentityToken"`
	ProviderId       string `json:"ProviderId"`
	DurationSeconds  int    `json:"DurationSeconds"`
	Policy           string `json:"Policy"`
	PolicyArns       []struct {
		Arn string `json:"arn"`
	} `json:"PolicyArns"`
}

type assumeRoleWithWebIdentityOutput struct {
	Credentials                 Credentials     `json:"Credentials"`
	SubjectFromWebIdentityToken string          `json:"SubjectFromWebIdentityToken"`
	AssumedRoleUser             AssumedRoleUser `json:"AssumedRoleUser"`
	PackedPolicySize            int             `json:"PackedPolicySize"`
	Provider                    string          `json:"Provider,omitempty"`
	Audience                    string          `json:"Audience,omitempty"`
}

// assumeRoleWithWebIdentity uses token claims to evaluate a configured role trust policy.
func (s *Service) assumeRoleWithWebIdentity(ctx context.Context, in *assumeRoleWithWebIdentityInput) (*assumeRoleWithWebIdentityOutput, error) {
	if in.WebIdentityToken == "" {
		return nil, protocol.Invalid("WebIdentityToken is required.")
	}
	session := awslocal.Session{SessionPolicy: in.Policy}
	for _, entry := range in.PolicyArns {
		session.PolicyARNs = append(session.PolicyARNs, entry.Arn)
	}
	subject, provider, audience := in.RoleSessionName, in.ProviderId, ""
	authorize := s.trust
	if authorize == nil && s.requiresLocalWebIdentity(ctx, in.RoleArn, in.WebIdentityToken) {
		authorize = s.webIdentity.localTrust
	}
	if authorize != nil {
		trust, sub, iss, aud, err := s.webIdentityTrust(ctx, in)
		if err != nil {
			return nil, err
		}
		if err := authorize(ctx, trust); err != nil {
			return nil, err
		}
		subject, provider, audience = sub, iss, aud
	}
	user, creds, err := s.assume(ctx, in.RoleArn, in.RoleSessionName, in.DurationSeconds, session)
	if err != nil {
		return nil, err
	}
	return &assumeRoleWithWebIdentityOutput{Credentials: creds, AssumedRoleUser: user,
		SubjectFromWebIdentityToken: subject, Provider: provider, Audience: audience}, nil
}

type assumeRoleWithSAMLInput struct {
	RoleArn         string `json:"RoleArn"`
	PrincipalArn    string `json:"PrincipalArn"`
	SAMLAssertion   string `json:"SAMLAssertion"`
	DurationSeconds int    `json:"DurationSeconds"`
}

type assumeRoleWithSAMLOutput struct {
	Credentials     Credentials     `json:"Credentials"`
	AssumedRoleUser AssumedRoleUser `json:"AssumedRoleUser"`
	Subject         string          `json:"Subject"`
	Issuer          string          `json:"Issuer"`
}

func (s *Service) assumeRoleWithSAML(ctx context.Context, in *assumeRoleWithSAMLInput) (*assumeRoleWithSAMLOutput, error) {
	if s.trust != nil {
		if err := s.trust(ctx, TrustRequest{Action: "sts:AssumeRoleWithSAML", RoleARN: in.RoleArn, Principal: in.PrincipalArn, PrincipalType: "Federated"}); err != nil {
			return nil, err
		}
	}
	user, creds, err := s.assume(ctx, in.RoleArn, "saml-session", in.DurationSeconds, awslocal.Session{})
	if err != nil {
		return nil, err
	}
	return &assumeRoleWithSAMLOutput{Credentials: creds, AssumedRoleUser: user, Issuer: in.PrincipalArn}, nil
}

// IssueRoleCredentials issues credentials that act as roleARN's assumed-role
// session, as AssumeRoleWithWebIdentity does. Cognito identity pools use it
// to give an identity the role its pool maps it to.
func (s *Service) IssueRoleCredentials(ctx context.Context, roleARN, sessionName string, d time.Duration) (accessKey, secretKey, sessionToken string, expires time.Time, err error) {
	if s.trust != nil {
		keys, _ := ctx.Value(cognitoTrustKey{}).(map[string][]string)
		request := TrustRequest{Action: "sts:AssumeRoleWithWebIdentity", RoleARN: roleARN,
			Principal: "cognito-identity.amazonaws.com", PrincipalType: "Federated", Context: keys}
		if err := s.trust(ctx, request); err != nil {
			return "", "", "", time.Time{}, err
		}
	}
	_, creds, err := s.assume(ctx, roleARN, sessionName, int(d/time.Second), awslocal.Session{})
	if err != nil {
		return "", "", "", time.Time{}, err
	}
	return creds.AccessKeyId, creds.SecretAccessKey, creds.SessionToken, creds.Expiration.Time, nil
}

// assume issues session credentials for a role.
func (s *Service) assume(ctx context.Context, roleArn, session string, duration int, sessionData awslocal.Session) (AssumedRoleUser, Credentials, error) {
	account, roleName, ok := ParseRoleArn(roleArn)
	if !ok {
		return AssumedRoleUser{}, Credentials{}, protocol.Invalid("%q isn't a role ARN, like arn:aws:iam::000000000000:role/name.", roleArn)
	}
	if !validSessionName(session) {
		return AssumedRoleUser{}, Credentials{}, protocol.Invalid("RoleSessionName must be 2 to 64 letters, digits or =,.@- characters.")
	}
	d, err := sessionDuration(duration, 3600, 43200)
	if err != nil {
		return AssumedRoleUser{}, Credentials{}, err
	}
	roleID, found := "", false
	if s.roles != nil {
		roleID, found = s.roles(ctx, account, roleName)
	}
	if !found {
		roleID = awslocal.StableID("AROA", account+"/"+roleName)
	}
	user := AssumedRoleUser{
		AssumedRoleId: roleID + ":" + session,
		Arn:           fmt.Sprintf("arn:aws:sts::%s:assumed-role/%s/%s", account, roleName, session),
	}
	creds, err := s.issue(account, user.Arn, user.AssumedRoleId, d, sessionData)
	return user, creds, err
}

type getSessionTokenInput struct {
	DurationSeconds int    `json:"DurationSeconds"`
	SerialNumber    string `json:"SerialNumber"`
	TokenCode       string `json:"TokenCode"`
}

type getSessionTokenOutput struct {
	Credentials Credentials `json:"Credentials"`
}

// getSessionToken issues credentials that act as the caller.
func (s *Service) getSessionToken(ctx context.Context, in *getSessionTokenInput) (*getSessionTokenOutput, error) {
	d, err := sessionDuration(in.DurationSeconds, 43200, 129600)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	withMFA, err := s.checkMFA(ctx, in.SerialNumber, in.TokenCode)
	if err != nil {
		return nil, err
	}
	session := awslocal.Session{MFA: withMFA}
	if withMFA {
		session.MFATime = s.now().Unix()
	}
	creds, err := s.issue(c.Account, c.Arn, c.UserID, d, session)
	return &getSessionTokenOutput{Credentials: creds}, err
}

type getFederationTokenInput struct {
	Name            string `json:"Name"`
	Policy          string `json:"Policy"`
	DurationSeconds int    `json:"DurationSeconds"`
	Tags            []Tag  `json:"Tags"`
}

type federatedUser struct {
	FederatedUserId string `json:"FederatedUserId"`
	Arn             string `json:"Arn"`
}

type getFederationTokenOutput struct {
	Credentials      Credentials   `json:"Credentials"`
	FederatedUser    federatedUser `json:"FederatedUser"`
	PackedPolicySize int           `json:"PackedPolicySize"`
}

func (s *Service) getFederationToken(ctx context.Context, in *getFederationTokenInput) (*getFederationTokenOutput, error) {
	if !validSessionName(in.Name) || len(in.Name) > 32 {
		return nil, protocol.Invalid("Name must be 2 to 32 letters, digits or =,.@- characters.")
	}
	d, err := sessionDuration(in.DurationSeconds, 43200, 129600)
	if err != nil {
		return nil, err
	}
	c := protocol.CallerFrom(ctx)
	fu := federatedUser{FederatedUserId: c.Account + ":" + in.Name, Arn: fmt.Sprintf("arn:aws:sts::%s:federated-user/%s", c.Account, in.Name)}
	creds, err := s.issue(c.Account, fu.Arn, fu.FederatedUserId, d, awslocal.Session{SessionPolicy: in.Policy})
	return &getFederationTokenOutput{Credentials: creds, FederatedUser: fu}, err
}

type getAccessKeyInfoInput struct {
	AccessKeyId string `json:"AccessKeyId"`
}

type getAccessKeyInfoOutput struct {
	Account string `json:"Account"`
}

func (s *Service) getAccessKeyInfo(_ context.Context, in *getAccessKeyInfoInput) (*getAccessKeyInfoOutput, error) {
	if id, ok := s.creds.Lookup(in.AccessKeyId); ok {
		return &getAccessKeyInfoOutput{Account: id.Account}, nil
	}
	if awslocal.ValidAccount(in.AccessKeyId) {
		return &getAccessKeyInfoOutput{Account: in.AccessKeyId}, nil
	}
	return &getAccessKeyInfoOutput{Account: awslocal.DefaultAccount}, nil
}

// issue records new session credentials for an identity.
func (s *Service) issue(account, arn, userID string, d time.Duration, session awslocal.Session) (Credentials, error) {
	c := Credentials{
		AccessKeyId:     awslocal.NewID("ASIA"),
		SecretAccessKey: awslocal.RandomSecret(40),
		SessionToken:    awslocal.RandomSecret(200),
		Expiration:      protocol.At(s.now().Add(d).Truncate(time.Second)),
	}
	err := s.creds.Put(awslocal.Identity{Session: session, AccessKey: c.AccessKeyId, Secret: c.SecretAccessKey, SessionToken: c.SessionToken,
		Account: account, Arn: arn, UserID: userID, Expires: c.Expiration.Time})
	return c, err
}

// ParseRoleArn splits arn:aws:iam::ACCOUNT:role/PATH/NAME.
func ParseRoleArn(arn string) (account, name string, ok bool) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "iam" || !awslocal.ValidAccount(parts[4]) {
		return "", "", false
	}
	resource, found := strings.CutPrefix(parts[5], "role/")
	if !found || resource == "" {
		return "", "", false
	}
	return parts[4], resource[strings.LastIndex(resource, "/")+1:], true
}

func validSessionName(s string) bool {
	if len(s) < 2 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_=,.@-", r)) {
			return false
		}
	}
	return true
}

func sessionDuration(seconds, def, max int) (time.Duration, error) {
	if seconds == 0 {
		seconds = def
	}
	if seconds < 900 || seconds > max {
		return 0, protocol.Invalid("DurationSeconds must be between 900 and %d.", max)
	}
	return time.Duration(seconds) * time.Second, nil
}
