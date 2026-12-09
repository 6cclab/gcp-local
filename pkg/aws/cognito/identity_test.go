package cognito_test

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidentity "github.com/aws/aws-sdk-go-v2/service/cognitoidentity"
	itypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentity/types"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// identityEnv is a user pool with a client and a user, and an identity pool
// that trusts the client.
type identityEnv struct {
	*env
	poolID, clientID, provider, identityPoolID string
	idToken                                    string
}

func (e *env) identityPool(t *testing.T, allowUnauth bool) *identityEnv {
	t.Helper()
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "id@example.test")
	res := e.signIn(t, aws.ToString(c.ClientId), "id@example.test", strong)
	provider := "cognito-idp." + region + ".amazonaws.com/" + poolID
	out, err := e.ident.CreateIdentityPool(e.ctx, &cidentity.CreateIdentityPoolInput{IdentityPoolName: aws.String("app"), AllowUnauthenticatedIdentities: allowUnauth,
		CognitoIdentityProviders: []itypes.CognitoIdentityProvider{{ProviderName: aws.String(provider), ClientId: c.ClientId}},
		IdentityPoolTags:         map[string]string{"team": "platform"}})
	ok(t, err)
	return &identityEnv{env: e, poolID: poolID, clientID: aws.ToString(c.ClientId), provider: provider, identityPoolID: aws.ToString(out.IdentityPoolId), idToken: aws.ToString(res.IdToken)}
}

func TestIdentityPoolLifecycle(t *testing.T) {
	e := start(t)
	out, err := e.ident.CreateIdentityPool(e.ctx, &cidentity.CreateIdentityPoolInput{IdentityPoolName: aws.String("app"), AllowUnauthenticatedIdentities: true,
		DeveloperProviderName: aws.String("login.example.test"), SupportedLoginProviders: map[string]string{"accounts.google.com": "client-1"},
		IdentityPoolTags: map[string]string{"team": "platform"}})
	ok(t, err)
	id := aws.ToString(out.IdentityPoolId)
	if len(id) != len("us-east-1:")+36 || id[:10] != "us-east-1:" {
		t.Errorf("identity pool ID = %s", id)
	}
	got := must[*cidentity.DescribeIdentityPoolOutput](t)(e.ident.DescribeIdentityPool(e.ctx, &cidentity.DescribeIdentityPoolInput{IdentityPoolId: aws.String(id)}))
	if aws.ToString(got.IdentityPoolName) != "app" || !got.AllowUnauthenticatedIdentities || aws.ToString(got.DeveloperProviderName) != "login.example.test" ||
		got.SupportedLoginProviders["accounts.google.com"] != "client-1" || got.IdentityPoolTags["team"] != "platform" {
		t.Errorf("pool = %+v", got)
	}
	_, err = e.ident.UpdateIdentityPool(e.ctx, &cidentity.UpdateIdentityPoolInput{IdentityPoolId: aws.String(id), IdentityPoolName: aws.String("app-2"), AllowUnauthenticatedIdentities: false})
	ok(t, err)
	got = must[*cidentity.DescribeIdentityPoolOutput](t)(e.ident.DescribeIdentityPool(e.ctx, &cidentity.DescribeIdentityPoolInput{IdentityPoolId: aws.String(id)}))
	if aws.ToString(got.IdentityPoolName) != "app-2" || got.AllowUnauthenticatedIdentities || len(got.SupportedLoginProviders) != 0 || got.IdentityPoolTags["team"] != "platform" {
		t.Errorf("updated pool = %+v", got)
	}
	list := must[*cidentity.ListIdentityPoolsOutput](t)(e.ident.ListIdentityPools(e.ctx, &cidentity.ListIdentityPoolsInput{MaxResults: aws.Int32(10)}))
	if len(list.IdentityPools) != 1 || aws.ToString(list.IdentityPools[0].IdentityPoolName) != "app-2" {
		t.Errorf("list = %+v", list.IdentityPools)
	}
	arn := "arn:aws:cognito-identity:us-east-1:000000000000:identitypool/" + id
	_, err = e.ident.TagResource(e.ctx, &cidentity.TagResourceInput{ResourceArn: aws.String(arn), Tags: map[string]string{"env": "dev"}})
	ok(t, err)
	if tags := must[*cidentity.ListTagsForResourceOutput](t)(e.ident.ListTagsForResource(e.ctx, &cidentity.ListTagsForResourceInput{ResourceArn: aws.String(arn)})).Tags; len(tags) != 2 {
		t.Errorf("tags = %v", tags)
	}
	_, err = e.ident.DeleteIdentityPool(e.ctx, &cidentity.DeleteIdentityPoolInput{IdentityPoolId: aws.String(id)})
	ok(t, err)
	_, err = e.ident.DescribeIdentityPool(e.ctx, &cidentity.DescribeIdentityPoolInput{IdentityPoolId: aws.String(id)})
	wantErr(t, err, "ResourceNotFoundException", "IdentityPool '"+id+"' not found")
	_, err = e.ident.CreateIdentityPool(e.ctx, &cidentity.CreateIdentityPoolInput{IdentityPoolName: aws.String("")})
	wantErr(t, err, "InvalidParameterException", "identityPoolName")
}

func TestGetIdFromAUserPoolToken(t *testing.T) {
	e := start(t)
	ip := e.identityPool(t, false)
	logins := map[string]string{ip.provider: ip.idToken}
	first := must[*cidentity.GetIdOutput](t)(e.ident.GetId(e.ctx, &cidentity.GetIdInput{IdentityPoolId: aws.String(ip.identityPoolID), Logins: logins}))
	if id := aws.ToString(first.IdentityId); len(id) != len("us-east-1:")+36 || id[:10] != "us-east-1:" {
		t.Errorf("identity ID = %s", id)
	}
	// The same user gets the same identity, from a new token.
	e.clock.Advance(time.Minute)
	second := e.signIn(t, ip.clientID, "id@example.test", strong)
	again := must[*cidentity.GetIdOutput](t)(e.ident.GetId(e.ctx, &cidentity.GetIdInput{IdentityPoolId: aws.String(ip.identityPoolID), Logins: map[string]string{ip.provider: aws.ToString(second.IdToken)}}))
	if aws.ToString(again.IdentityId) != aws.ToString(first.IdentityId) {
		t.Errorf("identity changed: %s then %s", aws.ToString(first.IdentityId), aws.ToString(again.IdentityId))
	}
	// Another user is another identity.
	e.confirmedUser(t, ip.poolID, ip.clientID, "other@example.test")
	other := e.signIn(t, ip.clientID, "other@example.test", strong)
	o := must[*cidentity.GetIdOutput](t)(e.ident.GetId(e.ctx, &cidentity.GetIdInput{IdentityPoolId: aws.String(ip.identityPoolID), Logins: map[string]string{ip.provider: aws.ToString(other.IdToken)}}))
	if aws.ToString(o.IdentityId) == aws.ToString(first.IdentityId) {
		t.Error("two users share an identity")
	}

	// What is refused.
	get := func(logins map[string]string) error {
		_, err := e.ident.GetId(e.ctx, &cidentity.GetIdInput{IdentityPoolId: aws.String(ip.identityPoolID), Logins: logins})
		return err
	}
	wantErr(t, get(nil), "NotAuthorizedException", "Unauthenticated access is not supported for this identity pool.")
	wantErr(t, get(map[string]string{ip.provider: aws.ToString(second.AccessToken)}), "NotAuthorizedException", "Token must be an ID token")
	wantErr(t, get(map[string]string{ip.provider: ip.idToken + "x"}), "NotAuthorizedException", "Invalid login token")
	wantErr(t, get(map[string]string{"graph.facebook.com": "token"}), "NotAuthorizedException", "Cognito user pool logins only")
	wantErr(t, get(map[string]string{"cognito-idp.us-east-1.amazonaws.com/us-east-1_Zzzzzzzzz": ip.idToken}), "NotAuthorizedException", "Couldn't find the user pool")
	// A token from a client the identity pool doesn't list.
	stranger := e.client(t, ip.poolID, nil)
	sres := e.signIn(t, aws.ToString(stranger.ClientId), "id@example.test", strong)
	wantErr(t, get(map[string]string{ip.provider: aws.ToString(sres.IdToken)}), "NotAuthorizedException", "Issuer doesn't match providerName")
	// An expired token.
	e.clock.Advance(2 * time.Hour)
	wantErr(t, get(logins), "NotAuthorizedException", "expired")
	_, err := e.ident.GetId(e.ctx, &cidentity.GetIdInput{IdentityPoolId: aws.String("us-east-1:00000000-0000-0000-0000-000000000000"), Logins: logins})
	wantErr(t, err, "ResourceNotFoundException", "not found")
}

func TestUnauthenticatedIdentitiesAndCredentials(t *testing.T) {
	e := start(t)
	ip := e.identityPool(t, true)
	pid := aws.String(ip.identityPoolID)
	unauthRole, authRole := "arn:aws:iam::000000000000:role/guest", "arn:aws:iam::000000000000:role/member"

	// With no roles set there is nothing to hand out.
	guest := must[*cidentity.GetIdOutput](t)(e.ident.GetId(e.ctx, &cidentity.GetIdInput{IdentityPoolId: pid}))
	_, err := e.ident.GetCredentialsForIdentity(e.ctx, &cidentity.GetCredentialsForIdentityInput{IdentityId: guest.IdentityId})
	wantErr(t, err, "InvalidIdentityPoolConfigurationException", "Invalid identity pool configuration")

	_, err = e.ident.SetIdentityPoolRoles(e.ctx, &cidentity.SetIdentityPoolRolesInput{IdentityPoolId: pid, Roles: map[string]string{"authenticated": authRole, "unauthenticated": unauthRole}})
	ok(t, err)
	roles := must[*cidentity.GetIdentityPoolRolesOutput](t)(e.ident.GetIdentityPoolRoles(e.ctx, &cidentity.GetIdentityPoolRolesInput{IdentityPoolId: pid}))
	if aws.ToString(roles.IdentityPoolId) != ip.identityPoolID || roles.Roles["authenticated"] != authRole || roles.Roles["unauthenticated"] != unauthRole {
		t.Errorf("roles = %+v", roles)
	}

	creds := must[*cidentity.GetCredentialsForIdentityOutput](t)(e.ident.GetCredentialsForIdentity(e.ctx, &cidentity.GetCredentialsForIdentityInput{IdentityId: guest.IdentityId}))
	if aws.ToString(creds.IdentityId) != aws.ToString(guest.IdentityId) || aws.ToString(creds.Credentials.AccessKeyId)[:4] != "ASIA" || aws.ToString(creds.Credentials.SecretKey) == "" || aws.ToString(creds.Credentials.SessionToken) == "" {
		t.Fatalf("credentials = %+v", creds)
	}
	if want := e.clock.Now().Add(time.Hour).Truncate(time.Second); !creds.Credentials.Expiration.Equal(want) {
		t.Errorf("expiration = %v, want %v", creds.Credentials.Expiration, want)
	}
	who := e.callerIdentity(t, creds.Credentials)
	if aws.ToString(who.Arn) != "arn:aws:sts::000000000000:assumed-role/guest/CognitoIdentityCredentials" {
		t.Errorf("unauthenticated caller = %s", aws.ToString(who.Arn))
	}

	// A login gets the authenticated role.
	known := must[*cidentity.GetIdOutput](t)(e.ident.GetId(e.ctx, &cidentity.GetIdInput{IdentityPoolId: pid, Logins: map[string]string{ip.provider: ip.idToken}}))
	creds = must[*cidentity.GetCredentialsForIdentityOutput](t)(e.ident.GetCredentialsForIdentity(e.ctx, &cidentity.GetCredentialsForIdentityInput{IdentityId: known.IdentityId, Logins: map[string]string{ip.provider: ip.idToken}}))
	if who := e.callerIdentity(t, creds.Credentials); aws.ToString(who.Arn) != "arn:aws:sts::000000000000:assumed-role/member/CognitoIdentityCredentials" {
		t.Errorf("authenticated caller = %s", aws.ToString(who.Arn))
	}
	// A bad token gets nothing.
	_, err = e.ident.GetCredentialsForIdentity(e.ctx, &cidentity.GetCredentialsForIdentityInput{IdentityId: known.IdentityId, Logins: map[string]string{ip.provider: ip.idToken + "x"}})
	wantErr(t, err, "NotAuthorizedException", "Invalid login token")

	// The OpenID token names the identity.
	tok := must[*cidentity.GetOpenIdTokenOutput](t)(e.ident.GetOpenIdToken(e.ctx, &cidentity.GetOpenIdTokenInput{IdentityId: known.IdentityId, Logins: map[string]string{ip.provider: ip.idToken}}))
	claims := claimsOf(t, aws.ToString(tok.Token))
	if aws.ToString(tok.IdentityId) != aws.ToString(known.IdentityId) || claims["sub"] != aws.ToString(known.IdentityId) || claims["aud"] != ip.identityPoolID || claims["iss"] != "cognito-identity.amazonaws.com" {
		t.Errorf("OpenID token claims = %v", claims)
	}

	// Listing and describing identities.
	list := must[*cidentity.ListIdentitiesOutput](t)(e.ident.ListIdentities(e.ctx, &cidentity.ListIdentitiesInput{IdentityPoolId: pid, MaxResults: aws.Int32(10)}))
	if len(list.Identities) != 2 || aws.ToString(list.Identities[0].IdentityId) != aws.ToString(guest.IdentityId) || len(list.Identities[0].Logins) != 0 {
		t.Fatalf("identities = %+v", list.Identities)
	}
	d := must[*cidentity.DescribeIdentityOutput](t)(e.ident.DescribeIdentity(e.ctx, &cidentity.DescribeIdentityInput{IdentityId: known.IdentityId}))
	if len(d.Logins) != 1 || d.Logins[0] != ip.provider || d.CreationDate == nil {
		t.Errorf("identity = %+v", d)
	}
	_, err = e.ident.DeleteIdentities(e.ctx, &cidentity.DeleteIdentitiesInput{IdentityIdsToDelete: []string{aws.ToString(guest.IdentityId)}})
	ok(t, err)
	_, err = e.ident.DescribeIdentity(e.ctx, &cidentity.DescribeIdentityInput{IdentityId: guest.IdentityId})
	wantErr(t, err, "ResourceNotFoundException", "")

	// Roles have to look like roles.
	_, err = e.ident.SetIdentityPoolRoles(e.ctx, &cidentity.SetIdentityPoolRolesInput{IdentityPoolId: pid, Roles: map[string]string{"authenticated": "not-an-arn"}})
	wantErr(t, err, "InvalidParameterException", "Invalid role ARN")
	// A pool that doesn't allow guests refuses them credentials.
	_, err = e.ident.UpdateIdentityPool(e.ctx, &cidentity.UpdateIdentityPoolInput{IdentityPoolId: pid, IdentityPoolName: aws.String("app"), AllowUnauthenticatedIdentities: false,
		CognitoIdentityProviders: []itypes.CognitoIdentityProvider{{ProviderName: aws.String(ip.provider), ClientId: aws.String(ip.clientID)}}})
	ok(t, err)
	other := must[*cidentity.GetIdOutput](t)(e.ident.GetId(e.ctx, &cidentity.GetIdInput{IdentityPoolId: pid, Logins: map[string]string{ip.provider: ip.idToken}}))
	_ = other
	_, err = e.ident.GetId(e.ctx, &cidentity.GetIdInput{IdentityPoolId: pid})
	wantErr(t, err, "NotAuthorizedException", "Unauthenticated access is not supported")
}

func TestIdentityRoleMappingsByGroupAndRules(t *testing.T) {
	e := start(t)
	ip := e.identityPool(t, false)
	pid := aws.String(ip.identityPoolID)
	ppid := aws.String(ip.poolID)
	auth, admin, ops := "arn:aws:iam::000000000000:role/member", "arn:aws:iam::000000000000:role/admin", "arn:aws:iam::000000000000:role/ops"
	_, err := e.idp.CreateGroup(e.ctx, &cidp.CreateGroupInput{UserPoolId: ppid, GroupName: aws.String("admins"), RoleArn: aws.String(admin), Precedence: aws.Int32(1)})
	ok(t, err)
	mappingKey := ip.provider + ":" + ip.clientID
	set := func(m itypes.RoleMapping) {
		_, err := e.ident.SetIdentityPoolRoles(e.ctx, &cidentity.SetIdentityPoolRolesInput{IdentityPoolId: pid, Roles: map[string]string{"authenticated": auth},
			RoleMappings: map[string]itypes.RoleMapping{mappingKey: m}})
		ok(t, err)
	}
	roleOf := func(idToken string) (string, error) {
		logins := map[string]string{ip.provider: idToken}
		id := must[*cidentity.GetIdOutput](t)(e.ident.GetId(e.ctx, &cidentity.GetIdInput{IdentityPoolId: pid, Logins: logins}))
		creds, err := e.ident.GetCredentialsForIdentity(e.ctx, &cidentity.GetCredentialsForIdentityInput{IdentityId: id.IdentityId, Logins: logins})
		if err != nil {
			return "", err
		}
		arn := aws.ToString(e.callerIdentity(t, creds.Credentials).Arn)
		return arn[len("arn:aws:sts::000000000000:assumed-role/") : len(arn)-len("/CognitoIdentityCredentials")], nil
	}
	fresh := func() string { return aws.ToString(e.signIn(t, ip.clientID, "id@example.test", strong).IdToken) }

	// Token mapping: the group's role, or the authenticated role when there isn't one.
	set(itypes.RoleMapping{Type: itypes.RoleMappingTypeToken, AmbiguousRoleResolution: itypes.AmbiguousRoleResolutionTypeAuthenticatedRole})
	if got, err := roleOf(fresh()); err != nil || got != "member" {
		t.Errorf("no groups: %s %v", got, err)
	}
	_, err = e.idp.AdminAddUserToGroup(e.ctx, &cidp.AdminAddUserToGroupInput{UserPoolId: ppid, Username: aws.String("id@example.test"), GroupName: aws.String("admins")})
	ok(t, err)
	if got, err := roleOf(fresh()); err != nil || got != "admin" {
		t.Errorf("in admins: %s %v", got, err)
	}

	// Rules mapping on a claim, with Deny when nothing matches.
	set(itypes.RoleMapping{Type: itypes.RoleMappingTypeRules, AmbiguousRoleResolution: itypes.AmbiguousRoleResolutionTypeDeny,
		RulesConfiguration: &itypes.RulesConfigurationType{Rules: []itypes.MappingRule{
			{Claim: aws.String("email"), MatchType: itypes.MappingRuleMatchTypeStartsWith, Value: aws.String("ops-"), RoleARN: aws.String(ops)},
			{Claim: aws.String("cognito:groups"), MatchType: itypes.MappingRuleMatchTypeEquals, Value: aws.String("admins"), RoleARN: aws.String(admin)},
		}}})
	if got, err := roleOf(fresh()); err != nil || got != "admin" {
		t.Errorf("rule on groups: %s %v", got, err)
	}
	_, err = e.idp.AdminRemoveUserFromGroup(e.ctx, &cidp.AdminRemoveUserFromGroupInput{UserPoolId: ppid, Username: aws.String("id@example.test"), GroupName: aws.String("admins")})
	ok(t, err)
	_, err = roleOf(fresh())
	wantErr(t, err, "NotAuthorizedException", "forbidden")
	set(itypes.RoleMapping{Type: itypes.RoleMappingTypeRules, AmbiguousRoleResolution: itypes.AmbiguousRoleResolutionTypeAuthenticatedRole,
		RulesConfiguration: &itypes.RulesConfigurationType{Rules: []itypes.MappingRule{{Claim: aws.String("email"), MatchType: itypes.MappingRuleMatchTypeContains, Value: aws.String("nomatch"), RoleARN: aws.String(ops)}}}})
	if got, err := roleOf(fresh()); err != nil || got != "member" {
		t.Errorf("no rule matches, falls back: %s %v", got, err)
	}
	got := must[*cidentity.GetIdentityPoolRolesOutput](t)(e.ident.GetIdentityPoolRoles(e.ctx, &cidentity.GetIdentityPoolRolesInput{IdentityPoolId: pid}))
	if m := got.RoleMappings[mappingKey]; m.Type != itypes.RoleMappingTypeRules || len(m.RulesConfiguration.Rules) != 1 {
		t.Errorf("stored mapping = %+v", m)
	}
	_, err = e.ident.SetIdentityPoolRoles(e.ctx, &cidentity.SetIdentityPoolRolesInput{IdentityPoolId: pid, Roles: map[string]string{"authenticated": auth},
		RoleMappings: map[string]itypes.RoleMapping{mappingKey: {Type: itypes.RoleMappingTypeRules}}})
	wantErr(t, err, "InvalidParameterException", "RulesConfiguration is required")
}

// callerIdentity asks STS who the credentials act as.
func (e *env) callerIdentity(t *testing.T, c *itypes.Credentials) *sts.GetCallerIdentityOutput {
	t.Helper()
	cfg := e.st.ConfigAs(aws.ToString(c.AccessKeyId), aws.ToString(c.SecretKey), aws.ToString(c.SessionToken))
	return must[*sts.GetCallerIdentityOutput](t)(sts.NewFromConfig(cfg).GetCallerIdentity(context.Background(), &sts.GetCallerIdentityInput{}))
}

// The service verifies its own tokens for other services, such as API
// Gateway's authorizers.
func TestVerifyTokenForOtherServices(t *testing.T) {
	e := start(t)
	var verifier awslocal.TokenVerifier = e.svc
	poolID := e.pool(t, "users", nil)
	other := e.pool(t, "other", nil)
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "v@example.test")
	res := e.signIn(t, aws.ToString(c.ClientId), "v@example.test", strong)
	arn := func(id string) string { return "arn:aws:cognito-idp:us-east-1:000000000000:userpool/" + id }

	for name, token := range map[string]string{"ID": aws.ToString(res.IdToken), "access": aws.ToString(res.AccessToken)} {
		claims, err := verifier.VerifyToken(e.ctx, arn(poolID), token)
		if err != nil || claims["token_use"] == nil || claims["sub"] == nil {
			t.Errorf("%s token: %v %v", name, claims, err)
		}
	}
	if _, err := verifier.VerifyToken(e.ctx, arn(other), aws.ToString(res.IdToken)); err == nil {
		t.Error("another pool accepted the token")
	}
	if _, err := verifier.VerifyToken(e.ctx, arn(poolID), aws.ToString(res.IdToken)+"x"); err == nil {
		t.Error("a damaged token verified")
	}
	if _, err := verifier.VerifyToken(e.ctx, "arn:aws:s3:::bucket", aws.ToString(res.IdToken)); err == nil {
		t.Error("an S3 ARN was accepted")
	}
	if _, err := verifier.VerifyToken(e.ctx, arn("us-east-1_Zzzzzzzzz"), aws.ToString(res.IdToken)); err == nil {
		t.Error("a pool that doesn't exist verified a token")
	}
	e.clock.Advance(61 * time.Minute)
	if _, err := verifier.VerifyToken(e.ctx, arn(poolID), aws.ToString(res.IdToken)); err == nil {
		t.Error("an expired token verified")
	}
}
