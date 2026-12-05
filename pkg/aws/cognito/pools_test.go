package cognito_test

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
)

func TestCreateAndDescribeUserPool(t *testing.T) {
	e := start(t)
	out, err := e.idp.CreateUserPool(e.ctx, &cidp.CreateUserPoolInput{PoolName: aws.String("app"),
		Schema: []types.SchemaAttributeType{
			{Name: aws.String("email"), Required: aws.Bool(true)},
			{Name: aws.String("tenant"), AttributeDataType: types.AttributeDataTypeString, Mutable: aws.Bool(false), StringAttributeConstraints: &types.StringAttributeConstraintsType{MinLength: aws.String("1"), MaxLength: aws.String("12")}},
		},
		UserPoolTags: map[string]string{"team": "platform"}})
	ok(t, err)
	p := out.UserPool
	if !regexp.MustCompile(`^us-east-1_[A-Za-z0-9]{9}$`).MatchString(aws.ToString(p.Id)) {
		t.Errorf("pool ID = %s", aws.ToString(p.Id))
	}
	if aws.ToString(p.Arn) != "arn:aws:cognito-idp:us-east-1:000000000000:userpool/"+aws.ToString(p.Id) {
		t.Errorf("ARN = %s", aws.ToString(p.Arn))
	}
	got := must[*cidp.DescribeUserPoolOutput](t)(e.idp.DescribeUserPool(e.ctx, &cidp.DescribeUserPoolInput{UserPoolId: p.Id})).UserPool
	pp := got.Policies.PasswordPolicy
	if aws.ToInt32(pp.MinimumLength) != 8 || !pp.RequireUppercase || !pp.RequireLowercase || !pp.RequireNumbers || !pp.RequireSymbols || pp.TemporaryPasswordValidityDays != 7 {
		t.Errorf("password policy = %+v", pp)
	}
	if got.MfaConfiguration != types.UserPoolMfaTypeOff || got.DeletionProtection != types.DeletionProtectionTypeInactive || got.UserPoolTags["team"] != "platform" ||
		got.UsernameConfiguration == nil || aws.ToBool(got.UsernameConfiguration.CaseSensitive) || aws.ToString(got.Name) != "app" || got.CreationDate == nil {
		t.Errorf("pool = %+v", got)
	}
	if rec := got.AccountRecoverySetting.RecoveryMechanisms; len(rec) != 2 || rec[0].Name != types.RecoveryOptionNameTypeVerifiedEmail || aws.ToInt32(rec[0].Priority) != 1 {
		t.Errorf("account recovery = %+v", rec)
	}
	attrs := map[string]types.SchemaAttributeType{}
	for _, a := range got.SchemaAttributes {
		attrs[aws.ToString(a.Name)] = a
	}
	if sub := attrs["sub"]; aws.ToBool(sub.Mutable) || !aws.ToBool(sub.Required) || sub.AttributeDataType != types.AttributeDataTypeString {
		t.Errorf("sub = %+v", sub)
	}
	if !aws.ToBool(attrs["email"].Required) || !aws.ToBool(attrs["name"].Mutable) || attrs["email_verified"].AttributeDataType != types.AttributeDataTypeBoolean {
		t.Errorf("standard attributes = %+v", attrs["email"])
	}
	if tenant, found := attrs["custom:tenant"]; !found || aws.ToBool(tenant.Mutable) || aws.ToString(tenant.StringAttributeConstraints.MaxLength) != "12" {
		t.Errorf("custom attribute = %+v", tenant)
	}
	if got.EstimatedNumberOfUsers != 0 {
		t.Errorf("users = %d", got.EstimatedNumberOfUsers)
	}

	_, err = e.idp.DescribeUserPool(e.ctx, &cidp.DescribeUserPoolInput{UserPoolId: aws.String("us-east-1_Zzzzzzzzz")})
	wantErr(t, err, "ResourceNotFoundException", "User pool us-east-1_Zzzzzzzzz does not exist.")
	_, err = e.idp.CreateUserPool(e.ctx, &cidp.CreateUserPoolInput{PoolName: aws.String("bad"), MfaConfiguration: "SOMETIMES"})
	wantErr(t, err, "InvalidParameterException", "mfaConfiguration")
	_, err = e.idp.CreateUserPool(e.ctx, &cidp.CreateUserPoolInput{PoolName: aws.String("bad"), Schema: []types.SchemaAttributeType{{Name: aws.String("x"), AttributeDataType: "Blob"}}})
	wantErr(t, err, "InvalidParameterException", "AttributeDataType")
}

func TestListUserPools(t *testing.T) {
	e := start(t)
	var ids []string
	for i := range 3 {
		ids = append(ids, e.pool(t, fmt.Sprintf("pool-%d", i), nil))
	}
	var got []string
	var token *string
	pages := 0
	for {
		out := must[*cidp.ListUserPoolsOutput](t)(e.idp.ListUserPools(e.ctx, &cidp.ListUserPoolsInput{MaxResults: aws.Int32(2), NextToken: token}))
		for _, p := range out.UserPools {
			got = append(got, aws.ToString(p.Id))
		}
		pages++
		if token = out.NextToken; token == nil {
			break
		}
	}
	if pages != 2 || strings.Join(got, ",") != strings.Join(ids, ",") {
		t.Errorf("listed %v in %d pages, want %v", got, pages, ids)
	}
	_, err := e.idp.ListUserPools(e.ctx, &cidp.ListUserPoolsInput{MaxResults: aws.Int32(0)})
	wantErr(t, err, "InvalidParameterException", "maxResults")
}

func TestUpdatePoolPolicyAndDeletionProtection(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) { in.DeletionProtection = types.DeletionProtectionTypeActive })
	c := e.client(t, poolID, nil)
	signUp := func(name, pw string) error {
		_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String(name), Password: aws.String(pw)})
		return err
	}
	wantErr(t, signUp("a", "short"), "InvalidPasswordException", "Password did not conform with policy: Password not long enough")
	wantErr(t, signUp("a", "alllowercase1!"), "InvalidPasswordException", "Password did not conform with policy: Password must have uppercase characters")
	wantErr(t, signUp("a", "ALLUPPERCASE1!"), "InvalidPasswordException", "Password must have lowercase characters")
	wantErr(t, signUp("a", "NoNumbers!!"), "InvalidPasswordException", "Password must have numeric characters")
	wantErr(t, signUp("a", "NoSymbols123"), "InvalidPasswordException", "Password must have symbol characters")
	ok(t, signUp("a", strong))

	_, err := e.idp.UpdateUserPool(e.ctx, &cidp.UpdateUserPoolInput{UserPoolId: aws.String(poolID), DeletionProtection: types.DeletionProtectionTypeActive,
		Policies: &types.UserPoolPolicyType{PasswordPolicy: &types.PasswordPolicyType{MinimumLength: aws.Int32(6), TemporaryPasswordValidityDays: 3}}})
	ok(t, err)
	got := must[*cidp.DescribeUserPoolOutput](t)(e.idp.DescribeUserPool(e.ctx, &cidp.DescribeUserPoolInput{UserPoolId: aws.String(poolID)})).UserPool
	if pp := got.Policies.PasswordPolicy; aws.ToInt32(pp.MinimumLength) != 6 || pp.TemporaryPasswordValidityDays != 3 {
		t.Errorf("policy = %+v", pp)
	}
	if got.EstimatedNumberOfUsers != 1 {
		t.Errorf("users = %d", got.EstimatedNumberOfUsers)
	}
	_, err = e.idp.DeleteUserPool(e.ctx, &cidp.DeleteUserPoolInput{UserPoolId: aws.String(poolID)})
	wantErr(t, err, "InvalidParameterException", "deletion protection is active")
	_, err = e.idp.UpdateUserPool(e.ctx, &cidp.UpdateUserPoolInput{UserPoolId: aws.String(poolID), DeletionProtection: types.DeletionProtectionTypeInactive})
	ok(t, err)
	_, err = e.idp.DeleteUserPool(e.ctx, &cidp.DeleteUserPoolInput{UserPoolId: aws.String(poolID)})
	ok(t, err)
	_, err = e.idp.DescribeUserPoolClient(e.ctx, &cidp.DescribeUserPoolClientInput{UserPoolId: aws.String(poolID), ClientId: c.ClientId})
	wantErr(t, err, "ResourceNotFoundException", "")
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String("b"), Password: aws.String(strong)})
	wantErr(t, err, "ResourceNotFoundException", "User pool client "+aws.ToString(c.ClientId)+" does not exist.")
}

func TestUsernameAttributesEmail(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "by-email", func(in *cidp.CreateUserPoolInput) {
		in.UsernameAttributes = []types.UsernameAttributeType{types.UsernameAttributeTypeEmail}
	})
	c := e.client(t, poolID, nil)
	_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String("not-an-email"), Password: aws.String(strong)})
	wantErr(t, err, "InvalidParameterException", "Username should be an email.")
	out, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String("Mixed.Case@Example.test"), Password: aws.String(strong)})
	ok(t, err)
	// The username is the sub; the email is an attribute.
	user := must[*cidp.AdminGetUserOutput](t)(e.idp.AdminGetUser(e.ctx, &cidp.AdminGetUserInput{UserPoolId: aws.String(poolID), Username: aws.String("mixed.case@example.test")}))
	if aws.ToString(user.Username) != aws.ToString(out.UserSub) {
		t.Errorf("username = %s, want the sub %s", aws.ToString(user.Username), aws.ToString(out.UserSub))
	}
	var email string
	for _, a := range user.UserAttributes {
		if aws.ToString(a.Name) == "email" {
			email = aws.ToString(a.Value)
		}
	}
	if email != "Mixed.Case@Example.test" {
		t.Errorf("email = %s", email)
	}
	_, err = e.idp.AdminConfirmSignUp(e.ctx, &cidp.AdminConfirmSignUpInput{UserPoolId: aws.String(poolID), Username: aws.String("Mixed.Case@Example.test")})
	ok(t, err)
	res := e.signIn(t, aws.ToString(c.ClientId), "mixed.case@example.test", strong)
	if claims := e.verify(t, poolID, aws.ToString(res.IdToken)); claims["cognito:username"] != aws.ToString(out.UserSub) {
		t.Errorf("claims = %v", claims)
	}
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String("MIXED.CASE@example.test"), Password: aws.String(strong)})
	wantErr(t, err, "UsernameExistsException", "")
}

func TestAliasAttributesSignInByVerifiedEmail(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "alias", func(in *cidp.CreateUserPoolInput) {
		in.AliasAttributes = []types.AliasAttributeType{types.AliasAttributeTypeEmail}
	})
	c := e.client(t, poolID, nil)
	_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String("jane@example.test"), Password: aws.String(strong)})
	wantErr(t, err, "InvalidParameterException", "Username cannot be of email format, since user pool is configured for email alias.")
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String("jane"), Password: aws.String(strong),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String("jane@example.test")}}})
	ok(t, err)
	_, err = e.idp.ConfirmSignUp(e.ctx, &cidp.ConfirmSignUpInput{ClientId: c.ClientId, Username: aws.String("jane"), ConfirmationCode: aws.String(e.lastCode(t, "jane@example.test"))})
	ok(t, err)
	res := e.signIn(t, aws.ToString(c.ClientId), "jane@example.test", strong)
	if claims := e.verify(t, poolID, aws.ToString(res.IdToken)); claims["cognito:username"] != "jane" {
		t.Errorf("claims = %v", claims)
	}
	// An unverified email isn't an alias.
	_, err = e.idp.AdminCreateUser(e.ctx, &cidp.AdminCreateUserInput{UserPoolId: aws.String(poolID), Username: aws.String("sam"), TemporaryPassword: aws.String(strong), MessageAction: types.MessageActionTypeSuppress,
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String("sam@example.test")}}})
	ok(t, err)
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth, AuthParameters: map[string]string{"USERNAME": "sam@example.test", "PASSWORD": strong}})
	wantErr(t, err, "UserNotFoundException", "")
}

func TestUsernameCaseSensitivity(t *testing.T) {
	e := start(t)
	insensitive := e.pool(t, "insensitive", nil)
	ic := e.client(t, insensitive, nil)
	_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: ic.ClientId, Username: aws.String("Alice"), Password: aws.String(strong)})
	ok(t, err)
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: ic.ClientId, Username: aws.String("alice"), Password: aws.String(strong)})
	wantErr(t, err, "UsernameExistsException", "")
	got := must[*cidp.AdminGetUserOutput](t)(e.idp.AdminGetUser(e.ctx, &cidp.AdminGetUserInput{UserPoolId: aws.String(insensitive), Username: aws.String("ALICE")}))
	if aws.ToString(got.Username) != "Alice" {
		t.Errorf("username = %s, want the case it was made with", aws.ToString(got.Username))
	}
	sensitive := e.pool(t, "sensitive", func(in *cidp.CreateUserPoolInput) {
		in.UsernameConfiguration = &types.UsernameConfigurationType{CaseSensitive: aws.Bool(true)}
	})
	sc := e.client(t, sensitive, nil)
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: sc.ClientId, Username: aws.String("Alice"), Password: aws.String(strong)})
	ok(t, err)
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: sc.ClientId, Username: aws.String("alice"), Password: aws.String(strong)})
	ok(t, err)
	_, err = e.idp.AdminGetUser(e.ctx, &cidp.AdminGetUserInput{UserPoolId: aws.String(sensitive), Username: aws.String("ALICE")})
	wantErr(t, err, "UserNotFoundException", "")
}

func TestAttributeSchemaIsEnforced(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "schema", func(in *cidp.CreateUserPoolInput) {
		in.Schema = []types.SchemaAttributeType{
			{Name: aws.String("name"), Required: aws.Bool(true)},
			{Name: aws.String("tenant"), AttributeDataType: types.AttributeDataTypeString, Mutable: aws.Bool(false), StringAttributeConstraints: &types.StringAttributeConstraintsType{MinLength: aws.String("2"), MaxLength: aws.String("8")}},
			{Name: aws.String("level"), AttributeDataType: types.AttributeDataTypeNumber, NumberAttributeConstraints: &types.NumberAttributeConstraintsType{MinValue: aws.String("1"), MaxValue: aws.String("10")}},
		}
	})
	c := e.client(t, poolID, nil)
	attr := func(k, v string) types.AttributeType {
		return types.AttributeType{Name: aws.String(k), Value: aws.String(v)}
	}
	signUp := func(attrs ...types.AttributeType) error {
		_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String("u"), Password: aws.String(strong), UserAttributes: attrs})
		return err
	}
	wantErr(t, signUp(attr("email", "u@example.test")), "InvalidParameterException", "name: The attribute is required")
	wantErr(t, signUp(attr("name", "U"), attr("custom:nope", "x")), "InvalidParameterException", "Type for attribute {custom:nope} could not be determined")
	wantErr(t, signUp(attr("name", "U"), attr("custom:level", "11")), "InvalidParameterException", "custom:level")
	wantErr(t, signUp(attr("name", "U"), attr("custom:level", "many")), "InvalidParameterException", "custom:level")
	wantErr(t, signUp(attr("name", "U"), attr("custom:tenant", "x")), "InvalidParameterException", "custom:tenant")
	wantErr(t, signUp(attr("name", "U"), attr("email", "not an email")), "InvalidParameterException", "Invalid email address format.")
	wantErr(t, signUp(attr("name", "U"), attr("phone_number", "555-1234")), "InvalidParameterException", "Invalid phone number format.")
	ok(t, signUp(attr("name", "U"), attr("custom:tenant", "acme"), attr("custom:level", "3")))
	_, err := e.idp.AdminConfirmSignUp(e.ctx, &cidp.AdminConfirmSignUpInput{UserPoolId: aws.String(poolID), Username: aws.String("u")})
	ok(t, err)
	res := e.signIn(t, aws.ToString(c.ClientId), "u", strong)
	claims := e.verify(t, poolID, aws.ToString(res.IdToken))
	if claims["custom:tenant"] != "acme" || claims["custom:level"] != float64(3) || claims["name"] != "U" {
		t.Errorf("claims = %v", claims)
	}

	// An immutable attribute can be set once.
	_, err = e.idp.UpdateUserAttributes(e.ctx, &cidp.UpdateUserAttributesInput{AccessToken: res.AccessToken, UserAttributes: []types.AttributeType{attr("custom:tenant", "other")}})
	wantErr(t, err, "InvalidParameterException", "user.custom:tenant: Attribute cannot be updated. (changing an immutable attribute)")
	_, err = e.idp.UpdateUserAttributes(e.ctx, &cidp.UpdateUserAttributesInput{AccessToken: res.AccessToken, UserAttributes: []types.AttributeType{attr("custom:level", "7"), attr("name", "Ursula")}})
	ok(t, err)
	// Required attributes can't be deleted; others can.
	_, err = e.idp.DeleteUserAttributes(e.ctx, &cidp.DeleteUserAttributesInput{AccessToken: res.AccessToken, UserAttributeNames: []string{"name"}})
	wantErr(t, err, "InvalidParameterException", "Cannot delete the attribute name.")
	_, err = e.idp.DeleteUserAttributes(e.ctx, &cidp.DeleteUserAttributesInput{AccessToken: res.AccessToken, UserAttributeNames: []string{"custom:level"}})
	ok(t, err)
	user := must[*cidp.GetUserOutput](t)(e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: res.AccessToken}))
	for _, a := range user.UserAttributes {
		if aws.ToString(a.Name) == "custom:level" {
			t.Error("custom:level is still set")
		}
	}
}

func TestEmailChangeNeedsVerification(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "old@example.test")
	_, err := e.idp.AdminUpdateUserAttributes(e.ctx, &cidp.AdminUpdateUserAttributesInput{UserPoolId: aws.String(poolID), Username: aws.String("old@example.test"),
		UserAttributes: []types.AttributeType{{Name: aws.String("email_verified"), Value: aws.String("true")}}})
	ok(t, err)
	res := e.signIn(t, aws.ToString(c.ClientId), "old@example.test", strong)

	out, err := e.idp.UpdateUserAttributes(e.ctx, &cidp.UpdateUserAttributesInput{AccessToken: res.AccessToken,
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String("new@example.test")}}})
	ok(t, err)
	if len(out.CodeDeliveryDetailsList) != 1 || aws.ToString(out.CodeDeliveryDetailsList[0].Destination) != "n***@e***.test" {
		t.Fatalf("details = %+v", out.CodeDeliveryDetailsList)
	}
	user := must[*cidp.GetUserOutput](t)(e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: res.AccessToken}))
	attrs := map[string]string{}
	for _, a := range user.UserAttributes {
		attrs[aws.ToString(a.Name)] = aws.ToString(a.Value)
	}
	if attrs["email"] != "new@example.test" || attrs["email_verified"] != "false" {
		t.Errorf("attributes = %v", attrs)
	}
	_, err = e.idp.VerifyUserAttribute(e.ctx, &cidp.VerifyUserAttributeInput{AccessToken: res.AccessToken, AttributeName: aws.String("email"), Code: aws.String("000000")})
	wantErr(t, err, "CodeMismatchException", "")
	_, err = e.idp.VerifyUserAttribute(e.ctx, &cidp.VerifyUserAttributeInput{AccessToken: res.AccessToken, AttributeName: aws.String("email"), Code: aws.String(e.lastCode(t, "new@example.test"))})
	ok(t, err)
	user = must[*cidp.GetUserOutput](t)(e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: res.AccessToken}))
	for _, a := range user.UserAttributes {
		if aws.ToString(a.Name) == "email_verified" && aws.ToString(a.Value) != "true" {
			t.Errorf("email_verified = %s", aws.ToString(a.Value))
		}
	}
	// Asking for a code again.
	gc, err := e.idp.GetUserAttributeVerificationCode(e.ctx, &cidp.GetUserAttributeVerificationCodeInput{AccessToken: res.AccessToken, AttributeName: aws.String("email")})
	ok(t, err)
	if gc.CodeDeliveryDetails == nil || len(e.outbox(t, "new@example.test")) != 2 {
		t.Errorf("verification code: %+v, %d messages", gc.CodeDeliveryDetails, len(e.outbox(t, "new@example.test")))
	}
	_, err = e.idp.GetUserAttributeVerificationCode(e.ctx, &cidp.GetUserAttributeVerificationCodeInput{AccessToken: res.AccessToken, AttributeName: aws.String("name")})
	wantErr(t, err, "InvalidParameterException", "")
	// Administrators change the email without a code.
	before := len(e.outbox(t, "admin@example.test"))
	_, err = e.idp.AdminUpdateUserAttributes(e.ctx, &cidp.AdminUpdateUserAttributesInput{UserPoolId: aws.String(poolID), Username: aws.String("old@example.test"),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String("admin@example.test")}}})
	ok(t, err)
	if len(e.outbox(t, "admin@example.test")) != before {
		t.Error("AdminUpdateUserAttributes sent a code")
	}
}

func TestSelfServiceDeleteUser(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "gone@example.test")
	res := e.signIn(t, aws.ToString(c.ClientId), "gone@example.test", strong)
	_, err := e.idp.DeleteUser(e.ctx, &cidp.DeleteUserInput{AccessToken: res.AccessToken})
	ok(t, err)
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth, AuthParameters: map[string]string{"USERNAME": "gone@example.test", "PASSWORD": strong}})
	wantErr(t, err, "UserNotFoundException", "")
	_, err = e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: res.AccessToken})
	wantErr(t, err, "NotAuthorizedException", "")
	// A token from a pool that doesn't exist, or junk, is refused.
	_, err = e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: aws.String("not.a.token")})
	wantErr(t, err, "NotAuthorizedException", "Invalid Access Token")
	// Only users the pool allows to sign themselves up can.
	closed := e.pool(t, "closed", func(in *cidp.CreateUserPoolInput) {
		in.AdminCreateUserConfig = &types.AdminCreateUserConfigType{AllowAdminCreateUserOnly: true}
	})
	cc := e.client(t, closed, nil)
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: cc.ClientId, Username: aws.String("x"), Password: aws.String(strong)})
	wantErr(t, err, "NotAuthorizedException", "SignUp is not permitted for this user pool")
}

func TestClientsLifecycle(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	a := e.client(t, poolID, func(in *cidp.CreateUserPoolClientInput) {
		in.GenerateSecret = true
		in.ClientName = aws.String("web")
		in.CallbackURLs = []string{"https://app.example.test/callback"}
		in.LogoutURLs = []string{"https://app.example.test/bye"}
		in.AllowedOAuthFlows = []types.OAuthFlowType{"code"}
		in.AllowedOAuthScopes = []string{"openid", "email"}
		in.AllowedOAuthFlowsUserPoolClient = true
		in.SupportedIdentityProviders = []string{"COGNITO"}
		in.EnableTokenRevocation = aws.Bool(true)
		in.PreventUserExistenceErrors = types.PreventUserExistenceErrorTypesEnabled
	})
	if len(aws.ToString(a.ClientSecret)) != 51 || len(aws.ToString(a.ClientId)) != 26 {
		t.Errorf("client ID %q and secret %q", aws.ToString(a.ClientId), aws.ToString(a.ClientSecret))
	}
	if a.RefreshTokenValidity != 30 || aws.ToInt32(a.AuthSessionValidity) != 3 || !aws.ToBool(a.EnableTokenRevocation) {
		t.Errorf("defaults = %+v", a)
	}
	plain := e.client(t, poolID, func(in *cidp.CreateUserPoolClientInput) {
		in.ClientName = aws.String("spa")
		in.ExplicitAuthFlows = nil
	})
	if plain.ClientSecret != nil || len(plain.ExplicitAuthFlows) != 3 {
		t.Errorf("defaults for a plain client = %+v", plain)
	}
	got := must[*cidp.DescribeUserPoolClientOutput](t)(e.idp.DescribeUserPoolClient(e.ctx, &cidp.DescribeUserPoolClientInput{UserPoolId: aws.String(poolID), ClientId: a.ClientId})).UserPoolClient
	if aws.ToString(got.ClientSecret) != aws.ToString(a.ClientSecret) || got.CallbackURLs[0] != "https://app.example.test/callback" || got.AllowedOAuthScopes[1] != "email" || got.PreventUserExistenceErrors != types.PreventUserExistenceErrorTypesEnabled {
		t.Errorf("described = %+v", got)
	}
	// Update replaces the settings; what's left out goes back to its default.
	upd := must[*cidp.UpdateUserPoolClientOutput](t)(e.idp.UpdateUserPoolClient(e.ctx, &cidp.UpdateUserPoolClientInput{UserPoolId: aws.String(poolID), ClientId: a.ClientId,
		ClientName: aws.String("web-2"), RefreshTokenValidity: 7})).UserPoolClient
	if aws.ToString(upd.ClientName) != "web-2" || upd.RefreshTokenValidity != 7 || len(upd.CallbackURLs) != 0 || aws.ToString(upd.ClientSecret) != aws.ToString(a.ClientSecret) || upd.PreventUserExistenceErrors != types.PreventUserExistenceErrorTypesLegacy {
		t.Errorf("updated = %+v", upd)
	}
	list := must[*cidp.ListUserPoolClientsOutput](t)(e.idp.ListUserPoolClients(e.ctx, &cidp.ListUserPoolClientsInput{UserPoolId: aws.String(poolID), MaxResults: aws.Int32(10)}))
	if len(list.UserPoolClients) != 2 || aws.ToString(list.UserPoolClients[0].ClientName) != "web-2" || aws.ToString(list.UserPoolClients[1].ClientName) != "spa" {
		t.Errorf("clients = %+v", list.UserPoolClients)
	}
	_, err := e.idp.DeleteUserPoolClient(e.ctx, &cidp.DeleteUserPoolClientInput{UserPoolId: aws.String(poolID), ClientId: a.ClientId})
	ok(t, err)
	_, err = e.idp.DescribeUserPoolClient(e.ctx, &cidp.DescribeUserPoolClientInput{UserPoolId: aws.String(poolID), ClientId: a.ClientId})
	wantErr(t, err, "ResourceNotFoundException", "User pool client "+aws.ToString(a.ClientId)+" does not exist.")
	_, err = e.idp.CreateUserPoolClient(e.ctx, &cidp.CreateUserPoolClientInput{UserPoolId: aws.String(poolID), ClientName: aws.String("x"), ExplicitAuthFlows: []types.ExplicitAuthFlowsType{"BOGUS"}})
	wantErr(t, err, "InvalidParameterException", "explicitAuthFlows")
}

func TestResourceServersDomainsProvidersAndTags(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	pid := aws.String(poolID)
	_, err := e.idp.CreateResourceServer(e.ctx, &cidp.CreateResourceServerInput{UserPoolId: pid, Identifier: aws.String("api"), Name: aws.String("API"),
		Scopes: []types.ResourceServerScopeType{{ScopeName: aws.String("read"), ScopeDescription: aws.String("Read")}}})
	ok(t, err)
	_, err = e.idp.CreateResourceServer(e.ctx, &cidp.CreateResourceServerInput{UserPoolId: pid, Identifier: aws.String("api"), Name: aws.String("API")})
	wantErr(t, err, "InvalidParameterException", "api already exists in user pool "+poolID)
	rs := must[*cidp.DescribeResourceServerOutput](t)(e.idp.DescribeResourceServer(e.ctx, &cidp.DescribeResourceServerInput{UserPoolId: pid, Identifier: aws.String("api")})).ResourceServer
	if aws.ToString(rs.Name) != "API" || len(rs.Scopes) != 1 {
		t.Errorf("resource server = %+v", rs)
	}
	_, err = e.idp.UpdateResourceServer(e.ctx, &cidp.UpdateResourceServerInput{UserPoolId: pid, Identifier: aws.String("api"), Name: aws.String("API v2"),
		Scopes: []types.ResourceServerScopeType{{ScopeName: aws.String("read"), ScopeDescription: aws.String("Read")}, {ScopeName: aws.String("write"), ScopeDescription: aws.String("Write")}}})
	ok(t, err)
	if list := must[*cidp.ListResourceServersOutput](t)(e.idp.ListResourceServers(e.ctx, &cidp.ListResourceServersInput{UserPoolId: pid, MaxResults: aws.Int32(10)})); len(list.ResourceServers) != 1 || len(list.ResourceServers[0].Scopes) != 2 {
		t.Errorf("list = %+v", list.ResourceServers)
	}
	_, err = e.idp.DeleteResourceServer(e.ctx, &cidp.DeleteResourceServerInput{UserPoolId: pid, Identifier: aws.String("api")})
	ok(t, err)
	_, err = e.idp.DescribeResourceServer(e.ctx, &cidp.DescribeResourceServerInput{UserPoolId: pid, Identifier: aws.String("api")})
	wantErr(t, err, "ResourceNotFoundException", "")

	// Domains.
	d := must[*cidp.DescribeUserPoolDomainOutput](t)(e.idp.DescribeUserPoolDomain(e.ctx, &cidp.DescribeUserPoolDomainInput{Domain: aws.String("my-app")}))
	if d.DomainDescription == nil || d.DomainDescription.Domain != nil {
		t.Errorf("a missing domain = %+v", d.DomainDescription)
	}
	_, err = e.idp.CreateUserPoolDomain(e.ctx, &cidp.CreateUserPoolDomainInput{UserPoolId: pid, Domain: aws.String("my-app")})
	ok(t, err)
	other := e.pool(t, "other", nil)
	_, err = e.idp.CreateUserPoolDomain(e.ctx, &cidp.CreateUserPoolDomainInput{UserPoolId: aws.String(other), Domain: aws.String("my-app")})
	wantErr(t, err, "InvalidParameterException", "already associated")
	d = must[*cidp.DescribeUserPoolDomainOutput](t)(e.idp.DescribeUserPoolDomain(e.ctx, &cidp.DescribeUserPoolDomainInput{Domain: aws.String("my-app")}))
	if aws.ToString(d.DomainDescription.UserPoolId) != poolID || aws.ToString(d.DomainDescription.Domain) != "my-app" || d.DomainDescription.Status != types.DomainStatusTypeActive || aws.ToString(d.DomainDescription.AWSAccountId) != account {
		t.Errorf("domain = %+v", d.DomainDescription)
	}
	if p := must[*cidp.DescribeUserPoolOutput](t)(e.idp.DescribeUserPool(e.ctx, &cidp.DescribeUserPoolInput{UserPoolId: pid})).UserPool; aws.ToString(p.Domain) != "my-app" {
		t.Errorf("pool domain = %q", aws.ToString(p.Domain))
	}
	_, err = e.idp.DeleteUserPoolDomain(e.ctx, &cidp.DeleteUserPoolDomainInput{UserPoolId: pid, Domain: aws.String("my-app")})
	ok(t, err)
	if d = must[*cidp.DescribeUserPoolDomainOutput](t)(e.idp.DescribeUserPoolDomain(e.ctx, &cidp.DescribeUserPoolDomainInput{Domain: aws.String("my-app")})); d.DomainDescription.Domain != nil {
		t.Error("the domain wasn't deleted")
	}

	// Identity providers are stored.
	_, err = e.idp.CreateIdentityProvider(e.ctx, &cidp.CreateIdentityProviderInput{UserPoolId: pid, ProviderName: aws.String("Google"), ProviderType: types.IdentityProviderTypeTypeGoogle,
		ProviderDetails: map[string]string{"client_id": "abc", "authorize_scopes": "email"}, AttributeMapping: map[string]string{"email": "email"}})
	ok(t, err)
	idp := must[*cidp.DescribeIdentityProviderOutput](t)(e.idp.DescribeIdentityProvider(e.ctx, &cidp.DescribeIdentityProviderInput{UserPoolId: pid, ProviderName: aws.String("Google")})).IdentityProvider
	if idp.ProviderDetails["client_id"] != "abc" || idp.AttributeMapping["email"] != "email" || idp.ProviderType != types.IdentityProviderTypeTypeGoogle {
		t.Errorf("provider = %+v", idp)
	}
	if list := must[*cidp.ListIdentityProvidersOutput](t)(e.idp.ListIdentityProviders(e.ctx, &cidp.ListIdentityProvidersInput{UserPoolId: pid})); len(list.Providers) != 1 {
		t.Errorf("providers = %+v", list.Providers)
	}
	_, err = e.idp.DeleteIdentityProvider(e.ctx, &cidp.DeleteIdentityProviderInput{UserPoolId: pid, ProviderName: aws.String("Google")})
	ok(t, err)

	// Tags.
	arn := aws.ToString(must[*cidp.DescribeUserPoolOutput](t)(e.idp.DescribeUserPool(e.ctx, &cidp.DescribeUserPoolInput{UserPoolId: pid})).UserPool.Arn)
	_, err = e.idp.TagResource(e.ctx, &cidp.TagResourceInput{ResourceArn: aws.String(arn), Tags: map[string]string{"env": "dev", "team": "x"}})
	ok(t, err)
	_, err = e.idp.UntagResource(e.ctx, &cidp.UntagResourceInput{ResourceArn: aws.String(arn), TagKeys: []string{"team"}})
	ok(t, err)
	if tags := must[*cidp.ListTagsForResourceOutput](t)(e.idp.ListTagsForResource(e.ctx, &cidp.ListTagsForResourceInput{ResourceArn: aws.String(arn)})).Tags; len(tags) != 1 || tags["env"] != "dev" {
		t.Errorf("tags = %v", tags)
	}
}

func TestGroupsAndTheirTokensClaims(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	pid := aws.String(poolID)
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "g@example.test")
	adminRole, devRole := "arn:aws:iam::000000000000:role/admin", "arn:aws:iam::000000000000:role/dev"
	_, err := e.idp.CreateGroup(e.ctx, &cidp.CreateGroupInput{UserPoolId: pid, GroupName: aws.String("devs"), Precedence: aws.Int32(5), RoleArn: aws.String(devRole), Description: aws.String("Developers")})
	ok(t, err)
	_, err = e.idp.CreateGroup(e.ctx, &cidp.CreateGroupInput{UserPoolId: pid, GroupName: aws.String("admins"), Precedence: aws.Int32(1), RoleArn: aws.String(adminRole)})
	ok(t, err)
	_, err = e.idp.CreateGroup(e.ctx, &cidp.CreateGroupInput{UserPoolId: pid, GroupName: aws.String("readers")})
	ok(t, err)
	_, err = e.idp.CreateGroup(e.ctx, &cidp.CreateGroupInput{UserPoolId: pid, GroupName: aws.String("devs")})
	wantErr(t, err, "GroupExistsException", "A group with the name devs already exists.")
	g := must[*cidp.GetGroupOutput](t)(e.idp.GetGroup(e.ctx, &cidp.GetGroupInput{UserPoolId: pid, GroupName: aws.String("devs")})).Group
	if aws.ToInt32(g.Precedence) != 5 || aws.ToString(g.RoleArn) != devRole || aws.ToString(g.Description) != "Developers" || g.CreationDate == nil {
		t.Errorf("group = %+v", g)
	}
	_, err = e.idp.UpdateGroup(e.ctx, &cidp.UpdateGroupInput{UserPoolId: pid, GroupName: aws.String("devs"), Precedence: aws.Int32(3)})
	ok(t, err)
	_, err = e.idp.AdminAddUserToGroup(e.ctx, &cidp.AdminAddUserToGroupInput{UserPoolId: pid, Username: aws.String("g@example.test"), GroupName: aws.String("nope")})
	wantErr(t, err, "ResourceNotFoundException", "")
	for _, name := range []string{"devs", "readers", "admins"} {
		_, err = e.idp.AdminAddUserToGroup(e.ctx, &cidp.AdminAddUserToGroupInput{UserPoolId: pid, Username: aws.String("g@example.test"), GroupName: aws.String(name)})
		ok(t, err)
	}
	for _, name := range []string{"admins", "devs", "readers"} {
		_ = name
	}
	groups := must[*cidp.AdminListGroupsForUserOutput](t)(e.idp.AdminListGroupsForUser(e.ctx, &cidp.AdminListGroupsForUserInput{UserPoolId: pid, Username: aws.String("g@example.test")})).Groups
	var names []string
	for _, g := range groups {
		names = append(names, aws.ToString(g.GroupName))
	}
	if strings.Join(names, ",") != "admins,devs,readers" {
		t.Errorf("groups by precedence = %v", names)
	}
	res := e.signIn(t, aws.ToString(c.ClientId), "g@example.test", strong)
	id, access := e.verify(t, poolID, aws.ToString(res.IdToken)), e.verify(t, poolID, aws.ToString(res.AccessToken))
	for name, claims := range map[string]map[string]any{"ID": id, "access": access} {
		gs, _ := claims["cognito:groups"].([]any)
		if len(gs) != 3 || gs[0] != "admins" || gs[1] != "devs" || gs[2] != "readers" {
			t.Errorf("%s token groups = %v", name, claims["cognito:groups"])
		}
	}
	if id["cognito:preferred_role"] != adminRole {
		t.Errorf("preferred role = %v", id["cognito:preferred_role"])
	}
	if roles, _ := id["cognito:roles"].([]any); len(roles) != 2 || roles[0] != adminRole || roles[1] != devRole {
		t.Errorf("roles = %v", id["cognito:roles"])
	}
	in := must[*cidp.ListUsersInGroupOutput](t)(e.idp.ListUsersInGroup(e.ctx, &cidp.ListUsersInGroupInput{UserPoolId: pid, GroupName: aws.String("devs")}))
	if len(in.Users) != 1 || aws.ToString(in.Users[0].Username) != "g@example.test" {
		t.Errorf("users in group = %+v", in.Users)
	}
	_, err = e.idp.AdminRemoveUserFromGroup(e.ctx, &cidp.AdminRemoveUserFromGroupInput{UserPoolId: pid, Username: aws.String("g@example.test"), GroupName: aws.String("admins")})
	ok(t, err)
	id = e.verify(t, poolID, aws.ToString(e.signIn(t, aws.ToString(c.ClientId), "g@example.test", strong).IdToken))
	if id["cognito:preferred_role"] != devRole {
		t.Errorf("preferred role after leaving admins = %v", id["cognito:preferred_role"])
	}
	// Deleting a group takes its members out.
	_, err = e.idp.DeleteGroup(e.ctx, &cidp.DeleteGroupInput{UserPoolId: pid, GroupName: aws.String("devs")})
	ok(t, err)
	if list := must[*cidp.ListGroupsOutput](t)(e.idp.ListGroups(e.ctx, &cidp.ListGroupsInput{UserPoolId: pid})); len(list.Groups) != 2 {
		t.Errorf("groups left = %d", len(list.Groups))
	}
	id = e.verify(t, poolID, aws.ToString(e.signIn(t, aws.ToString(c.ClientId), "g@example.test", strong).IdToken))
	if gs, _ := id["cognito:groups"].([]any); len(gs) != 1 || gs[0] != "readers" || id["cognito:roles"] != nil {
		t.Errorf("claims after deleting devs = %v", id)
	}
}

func TestListUsersFilters(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	pid := aws.String(poolID)
	c := e.client(t, poolID, nil)
	for _, name := range []string{"alice", "alan", "bob", "carol"} {
		_, err := e.idp.AdminCreateUser(e.ctx, &cidp.AdminCreateUserInput{UserPoolId: pid, Username: aws.String(name), MessageAction: types.MessageActionTypeSuppress, TemporaryPassword: aws.String(strong),
			UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(name + "@example.test")}, {Name: aws.String("name"), Value: aws.String(strings.ToUpper(name[:1]) + name[1:])}}})
		ok(t, err)
	}
	_, err := e.idp.AdminSetUserPassword(e.ctx, &cidp.AdminSetUserPasswordInput{UserPoolId: pid, Username: aws.String("bob"), Password: aws.String(strong), Permanent: true})
	ok(t, err)
	_, err = e.idp.AdminDisableUser(e.ctx, &cidp.AdminDisableUserInput{UserPoolId: pid, Username: aws.String("carol")})
	ok(t, err)
	_ = c
	list := func(filter string, limit int32, token *string) ([]string, *string) {
		in := &cidp.ListUsersInput{UserPoolId: pid, PaginationToken: token}
		if filter != "" {
			in.Filter = aws.String(filter)
		}
		if limit > 0 {
			in.Limit = aws.Int32(limit)
		}
		out := must[*cidp.ListUsersOutput](t)(e.idp.ListUsers(e.ctx, in))
		var names []string
		for _, u := range out.Users {
			names = append(names, aws.ToString(u.Username))
		}
		return names, out.PaginationToken
	}
	for filter, want := range map[string]string{
		``:                                  "alice,alan,bob,carol",
		`username = "bob"`:                  "bob",
		`username = "BOB"`:                  "bob",
		`username ^= "al"`:                  "alice,alan",
		`email = "carol@example.test"`:      "carol",
		`email ^= "a"`:                      "alice,alan",
		`name = "Alan"`:                     "alan",
		`cognito:user_status = "CONFIRMED"`: "bob",
		`cognito:user_status = "FORCE_CHANGE_PASSWORD"`: "alice,alan,carol",
		`status = "Disabled"`:                           "carol",
		`status = "Enabled"`:                            "alice,alan,bob",
		`email = "nobody@example.test"`:                 "",
	} {
		if got, _ := list(filter, 0, nil); strings.Join(got, ",") != want {
			t.Errorf("ListUsers(%s) = %v, want %s", filter, got, want)
		}
	}
	_, err = e.idp.ListUsers(e.ctx, &cidp.ListUsersInput{UserPoolId: pid, Filter: aws.String(`email contains "a"`)})
	wantErr(t, err, "InvalidParameterException", "Error while parsing filter")
	_, err = e.idp.ListUsers(e.ctx, &cidp.ListUsersInput{UserPoolId: pid, Filter: aws.String(`favourite_colour = "red"`)})
	wantErr(t, err, "InvalidParameterException", "Error while parsing filter")

	var all []string
	var token *string
	for pages := 0; pages < 5; pages++ {
		var page []string
		page, token = list("", 3, token)
		all = append(all, page...)
		if token == nil {
			break
		}
	}
	if strings.Join(all, ",") != "alice,alan,bob,carol" {
		t.Errorf("paged users = %v", all)
	}
	// AttributesToGet narrows what comes back, and sub always does.
	out := must[*cidp.ListUsersOutput](t)(e.idp.ListUsers(e.ctx, &cidp.ListUsersInput{UserPoolId: pid, AttributesToGet: []string{"email"}, Limit: aws.Int32(1)}))
	if n := len(out.Users[0].Attributes); n != 2 {
		t.Errorf("attributes = %+v", out.Users[0].Attributes)
	}
}

// SignUp, InitiateAuth and the other unsigned calls work with no
// credentials at all.
func TestUnsignedCallsNeedNoCredentials(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, nil)
	post := func(target, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, e.st.URL+"/", strings.NewReader(body))
		req.Header.Set("X-Amz-Target", "AWSCognitoIdentityProviderService."+target)
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		res, err := http.DefaultClient.Do(req)
		ok(t, err)
		defer res.Body.Close()
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := res.Body.Read(buf)
			sb.Write(buf[:n])
			if err != nil {
				break
			}
		}
		return res.StatusCode, sb.String()
	}
	status, body := post("SignUp", fmt.Sprintf(`{"ClientId":%q,"Username":"anon","Password":%q}`, aws.ToString(c.ClientId), strong))
	if status != 200 || !strings.Contains(body, `"UserSub"`) {
		t.Errorf("SignUp = %d %s", status, body)
	}
	status, body = post("InitiateAuth", fmt.Sprintf(`{"ClientId":%q,"AuthFlow":"USER_PASSWORD_AUTH","AuthParameters":{"USERNAME":"anon","PASSWORD":%q}}`, aws.ToString(c.ClientId), strong))
	if status != 400 || !strings.Contains(body, "UserNotConfirmedException") {
		t.Errorf("InitiateAuth = %d %s", status, body)
	}
	status, body = post("NoSuchOperation", `{}`)
	if status != 400 || !strings.Contains(body, "UnknownOperationException") {
		t.Errorf("unknown operation = %d %s", status, body)
	}
}
