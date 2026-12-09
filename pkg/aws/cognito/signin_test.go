package cognito_test

import (
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/cognito"
)

func TestSignUpConfirmAndPasswordSignIn(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, nil)
	email := "jane@example.test"

	out, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String(email), Password: aws.String(strong),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(email)}}})
	ok(t, err)
	if out.UserConfirmed || aws.ToString(out.UserSub) == "" {
		t.Fatalf("SignUp = %+v", out)
	}
	if d := out.CodeDeliveryDetails; aws.ToString(d.Destination) != "j***@e***.test" || d.DeliveryMedium != types.DeliveryMediumTypeEmail || aws.ToString(d.AttributeName) != "email" {
		t.Errorf("CodeDeliveryDetails = %+v", d)
	}
	msgs := e.outbox(t, email)
	if len(msgs) != 1 || msgs[0].Kind != "email" || msgs[0].Subject != "Your verification code" || !strings.HasPrefix(msgs[0].Body, "Your verification code is ") {
		t.Fatalf("outbox = %+v", msgs)
	}
	if len(msgs[0].Attributes["Code"]) != 6 {
		t.Errorf("code = %q", msgs[0].Attributes["Code"])
	}

	// Not confirmed yet.
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": email, "PASSWORD": strong}})
	wantErr(t, err, "UserNotConfirmedException", "User is not confirmed.")
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String(email), Password: aws.String(strong)})
	wantErr(t, err, "UsernameExistsException", "User already exists")

	confirm := e.lastCode(t, email)
	wrong := "000000"
	if confirm == wrong {
		wrong = "111111"
	}
	_, err = e.idp.ConfirmSignUp(e.ctx, &cidp.ConfirmSignUpInput{ClientId: c.ClientId, Username: aws.String(email), ConfirmationCode: aws.String(wrong)})
	wantErr(t, err, "CodeMismatchException", "Invalid verification code provided")
	_, err = e.idp.ConfirmSignUp(e.ctx, &cidp.ConfirmSignUpInput{ClientId: c.ClientId, Username: aws.String(email), ConfirmationCode: aws.String(confirm)})
	ok(t, err)
	_, err = e.idp.ConfirmSignUp(e.ctx, &cidp.ConfirmSignUpInput{ClientId: c.ClientId, Username: aws.String(email), ConfirmationCode: aws.String(confirm)})
	wantErr(t, err, "NotAuthorizedException", "User cannot be confirmed. Current status is CONFIRMED")

	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": email, "PASSWORD": "Wrong-Passw0rd!"}})
	wantErr(t, err, "NotAuthorizedException", "Incorrect username or password.")
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "nobody@example.test", "PASSWORD": strong}})
	wantErr(t, err, "UserNotFoundException", "User does not exist.")

	res := e.signIn(t, aws.ToString(c.ClientId), email, strong)
	if res.TokenType == nil || *res.TokenType != "Bearer" || res.ExpiresIn != 3600 || aws.ToString(res.RefreshToken) == "" {
		t.Errorf("result = %+v", res)
	}
	id := e.verify(t, poolID, aws.ToString(res.IdToken))
	if id["token_use"] != "id" || id["aud"] != aws.ToString(c.ClientId) || id["cognito:username"] != email ||
		id["email"] != email || id["email_verified"] != true || id["sub"] != aws.ToString(out.UserSub) {
		t.Errorf("ID token claims = %v", id)
	}
	for _, k := range []string{"auth_time", "iat", "exp", "jti", "origin_jti", "event_id"} {
		if id[k] == nil {
			t.Errorf("ID token has no %s", k)
		}
	}
	if exp, iat := id["exp"].(float64), id["iat"].(float64); exp-iat != 3600 {
		t.Errorf("ID token lives %v seconds", exp-iat)
	}
	access := e.verify(t, poolID, aws.ToString(res.AccessToken))
	if access["token_use"] != "access" || access["client_id"] != aws.ToString(c.ClientId) || access["scope"] != "aws.cognito.signin.user.admin" ||
		access["username"] != email || access["sub"] != id["sub"] || access["origin_jti"] != id["origin_jti"] {
		t.Errorf("access token claims = %v", access)
	}

	user := must[*cidp.GetUserOutput](t)(e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: res.AccessToken}))
	attrs := map[string]string{}
	for _, a := range user.UserAttributes {
		attrs[aws.ToString(a.Name)] = aws.ToString(a.Value)
	}
	if aws.ToString(user.Username) != email || attrs["email"] != email || attrs["email_verified"] != "true" || attrs["sub"] != aws.ToString(out.UserSub) {
		t.Errorf("GetUser = %v %v", aws.ToString(user.Username), attrs)
	}
	if aws.ToString(user.UserAttributes[0].Name) != "sub" {
		t.Errorf("attributes start with %s, want sub", aws.ToString(user.UserAttributes[0].Name))
	}

	// Another pool's key doesn't sign this pool's tokens.
	other := e.pool(t, "other", nil)
	if _, err := e.idp.AdminGetUser(e.ctx, &cidp.AdminGetUserInput{UserPoolId: aws.String(other), Username: aws.String(email)}); code(err) != "UserNotFoundException" {
		t.Errorf("AdminGetUser in another pool: %v", err)
	}
}

func TestConfirmationCodeExpires(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, nil)
	email := "late@example.test"
	_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String(email), Password: aws.String(strong),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(email)}}})
	ok(t, err)
	first := e.lastCode(t, email)
	e.clock.Advance(23 * time.Hour)
	// Asking again sends a new code, and the old one stops working.
	must[*cidp.ResendConfirmationCodeOutput](t)(e.idp.ResendConfirmationCode(e.ctx, &cidp.ResendConfirmationCodeInput{ClientId: c.ClientId, Username: aws.String(email)}))
	second := e.lastCode(t, email)
	if len(e.outbox(t, email)) != 2 {
		t.Fatalf("outbox has %d messages", len(e.outbox(t, email)))
	}
	if first != second {
		_, err = e.idp.ConfirmSignUp(e.ctx, &cidp.ConfirmSignUpInput{ClientId: c.ClientId, Username: aws.String(email), ConfirmationCode: aws.String(first)})
		wantErr(t, err, "CodeMismatchException", "")
	}
	e.clock.Advance(25 * time.Hour)
	_, err = e.idp.ConfirmSignUp(e.ctx, &cidp.ConfirmSignUpInput{ClientId: c.ClientId, Username: aws.String(email), ConfirmationCode: aws.String(second)})
	wantErr(t, err, "ExpiredCodeException", "Invalid code provided, please request a code again.")
}

func TestSRPSignIn(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, func(in *cidp.CreateUserPoolClientInput) {
		in.GenerateSecret = true
		in.ExplicitAuthFlows = []types.ExplicitAuthFlowsType{"ALLOW_USER_SRP_AUTH", "ALLOW_REFRESH_TOKEN_AUTH"}
	})
	if aws.ToString(c.ClientSecret) == "" {
		t.Fatal("no client secret")
	}
	email := "srp@example.test"
	hash := func(user string) *string { return aws.String(secretHash(c, user)) }

	// A client with a secret must send a SecretHash.
	_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String(email), Password: aws.String(strong)})
	wantErr(t, err, "NotAuthorizedException", "Unable to verify secret hash for client "+aws.ToString(c.ClientId))
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String(email), Password: aws.String(strong), SecretHash: aws.String("nope"),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(email)}}})
	wantErr(t, err, "NotAuthorizedException", "Unable to verify secret hash")
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String(email), Password: aws.String(strong), SecretHash: hash(email),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(email)}}})
	ok(t, err)
	_, err = e.idp.ConfirmSignUp(e.ctx, &cidp.ConfirmSignUpInput{ClientId: c.ClientId, Username: aws.String(email), SecretHash: hash(email),
		ConfirmationCode: aws.String(e.lastCode(t, email))})
	ok(t, err)

	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": email, "PASSWORD": strong, "SECRET_HASH": secretHash(c, email)}})
	wantErr(t, err, "InvalidParameterException", "USER_PASSWORD_AUTH flow not enabled for this client")

	srpSignIn := func(password string) (*cidp.RespondToAuthChallengeOutput, error) {
		client, err := cognito.NewSRPClient(poolID, strings.NewReader(strings.Repeat("seed-bytes-0123456789", 20)))
		ok(t, err)
		init := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserSrpAuth,
			AuthParameters: map[string]string{"USERNAME": email, "SRP_A": client.SRPA(), "SECRET_HASH": secretHash(c, email)}}))
		if init.ChallengeName != types.ChallengeNameTypePasswordVerifier || aws.ToString(init.Session) == "" {
			t.Fatalf("challenge = %s", init.ChallengeName)
		}
		p := init.ChallengeParameters
		for _, k := range []string{"USER_ID_FOR_SRP", "SALT", "SRP_B", "SECRET_BLOCK", "USERNAME"} {
			if p[k] == "" {
				t.Fatalf("challenge has no %s: %v", k, p)
			}
		}
		timestamp := e.clock.Now().UTC().Format("Mon Jan 2 15:04:05 UTC 2006")
		sig, err := client.Respond(p, password, timestamp)
		ok(t, err)
		return e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, ChallengeName: types.ChallengeNameTypePasswordVerifier,
			Session: init.Session, ChallengeResponses: map[string]string{"USERNAME": p["USERNAME"], "PASSWORD_CLAIM_SECRET_BLOCK": p["SECRET_BLOCK"],
				"PASSWORD_CLAIM_SIGNATURE": sig, "TIMESTAMP": timestamp, "SECRET_HASH": secretHash(c, p["USERNAME"])}})
	}
	out, err := srpSignIn(strong)
	ok(t, err)
	claims := e.verify(t, poolID, aws.ToString(out.AuthenticationResult.IdToken))
	if claims["cognito:username"] != email || claims["token_use"] != "id" {
		t.Errorf("claims = %v", claims)
	}
	_, err = srpSignIn("Wrong-Passw0rd!")
	wantErr(t, err, "NotAuthorizedException", "Incorrect username or password.")

	// A session is used once.
	client := must[*cognito.SRPClient](t)(cognito.NewSRPClient(poolID, strings.NewReader(strings.Repeat("another-seed-0123456", 20))))
	init := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserSrpAuth,
		AuthParameters: map[string]string{"USERNAME": email, "SRP_A": client.SRPA(), "SECRET_HASH": secretHash(c, email)}}))
	p := init.ChallengeParameters
	ts := e.clock.Now().UTC().Format("Mon Jan 2 15:04:05 UTC 2006")
	sig := must[string](t)(client.Respond(p, strong, ts))
	respond := func() error {
		_, err := e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, ChallengeName: types.ChallengeNameTypePasswordVerifier,
			Session: init.Session, ChallengeResponses: map[string]string{"USERNAME": p["USERNAME"], "PASSWORD_CLAIM_SECRET_BLOCK": p["SECRET_BLOCK"],
				"PASSWORD_CLAIM_SIGNATURE": sig, "TIMESTAMP": ts, "SECRET_HASH": secretHash(c, p["USERNAME"])}})
		return err
	}
	ok(t, respond())
	wantErr(t, respond(), "NotAuthorizedException", "Invalid session for the user.")

	// A session lasts three minutes.
	init = must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserSrpAuth,
		AuthParameters: map[string]string{"USERNAME": email, "SRP_A": client.SRPA(), "SECRET_HASH": secretHash(c, email)}}))
	e.clock.Advance(4 * time.Minute)
	wantErr(t, respond(), "NotAuthorizedException", "session is expired")

	// An SRP sign-in for a user that doesn't exist looks like any other
	// until the password is checked, when the client hides existence.
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserSrpAuth,
		AuthParameters: map[string]string{"USERNAME": "ghost@example.test", "SRP_A": client.SRPA(), "SECRET_HASH": secretHash(c, "ghost@example.test")}})
	wantErr(t, err, "UserNotFoundException", "User does not exist.")
}

func TestPreventUserExistenceErrors(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, func(in *cidp.CreateUserPoolClientInput) {
		in.PreventUserExistenceErrors = types.PreventUserExistenceErrorTypesEnabled
	})
	_, err := e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "ghost@example.test", "PASSWORD": strong}})
	wantErr(t, err, "NotAuthorizedException", "Incorrect username or password.")
	out, err := e.idp.ForgotPassword(e.ctx, &cidp.ForgotPasswordInput{ClientId: c.ClientId, Username: aws.String("ghost@example.test")})
	ok(t, err)
	if out.CodeDeliveryDetails == nil {
		t.Error("ForgotPassword for an unknown user told the caller so")
	}
	_, err = e.idp.ConfirmSignUp(e.ctx, &cidp.ConfirmSignUpInput{ClientId: c.ClientId, Username: aws.String("ghost@example.test"), ConfirmationCode: aws.String("123456")})
	wantErr(t, err, "CodeMismatchException", "")
	// The SRP start still answers a challenge, which no answer satisfies.
	srp := must[*cognito.SRPClient](t)(cognito.NewSRPClient(poolID, strings.NewReader(strings.Repeat("seed-for-ghost-01234", 20))))
	init := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserSrpAuth,
		AuthParameters: map[string]string{"USERNAME": "ghost@example.test", "SRP_A": srp.SRPA()}}))
	p := init.ChallengeParameters
	sig := must[string](t)(srp.Respond(p, strong, "Tue Dec 5 11:30:00 UTC 2026"))
	_, err = e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, ChallengeName: types.ChallengeNameTypePasswordVerifier, Session: init.Session,
		ChallengeResponses: map[string]string{"USERNAME": p["USERNAME"], "PASSWORD_CLAIM_SECRET_BLOCK": p["SECRET_BLOCK"], "PASSWORD_CLAIM_SIGNATURE": sig, "TIMESTAMP": "Tue Dec 5 11:30:00 UTC 2026"}})
	wantErr(t, err, "NotAuthorizedException", "Incorrect username or password.")
}

func TestRefreshTokensAndRevocation(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "r@example.test")
	res := e.signIn(t, aws.ToString(c.ClientId), "r@example.test", strong)

	e.clock.Advance(30 * time.Minute)
	out, err := e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeRefreshTokenAuth,
		AuthParameters: map[string]string{"REFRESH_TOKEN": aws.ToString(res.RefreshToken)}})
	ok(t, err)
	r := out.AuthenticationResult
	if aws.ToString(r.AccessToken) == aws.ToString(res.AccessToken) || r.RefreshToken != nil {
		t.Errorf("refresh result = %+v", r)
	}
	idClaims := e.verify(t, poolID, aws.ToString(r.IdToken))
	first := e.verify(t, poolID, aws.ToString(res.IdToken))
	if idClaims["auth_time"] != first["auth_time"] || idClaims["origin_jti"] != first["origin_jti"] || idClaims["iat"].(float64) != first["iat"].(float64)+1800 {
		t.Errorf("refreshed claims = %v, original = %v", idClaims, first)
	}
	// The first access token is past its hour by now.
	e.clock.Advance(31 * time.Minute)
	_, err = e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: res.AccessToken})
	wantErr(t, err, "NotAuthorizedException", "Access Token has expired")

	// Refresh tokens last thirty days by default.
	e.clock.Advance(24 * time.Hour * 30)
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeRefreshTokenAuth,
		AuthParameters: map[string]string{"REFRESH_TOKEN": aws.ToString(res.RefreshToken)}})
	wantErr(t, err, "NotAuthorizedException", "Invalid Refresh Token")

	// A revoked refresh token stops working, and so does the access token
	// issued with it.
	res = e.signIn(t, aws.ToString(c.ClientId), "r@example.test", strong)
	must[*cidp.GetUserOutput](t)(e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: res.AccessToken}))
	_, err = e.idp.RevokeToken(e.ctx, &cidp.RevokeTokenInput{ClientId: c.ClientId, Token: res.RefreshToken})
	ok(t, err)
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeRefreshTokenAuth,
		AuthParameters: map[string]string{"REFRESH_TOKEN": aws.ToString(res.RefreshToken)}})
	wantErr(t, err, "NotAuthorizedException", "Refresh Token has been revoked")
	_, err = e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: res.AccessToken})
	wantErr(t, err, "NotAuthorizedException", "Access Token has been revoked")

	// GlobalSignOut revokes every sign-in of the user.
	a, b := e.signIn(t, aws.ToString(c.ClientId), "r@example.test", strong), e.signIn(t, aws.ToString(c.ClientId), "r@example.test", strong)
	_, err = e.idp.GlobalSignOut(e.ctx, &cidp.GlobalSignOutInput{AccessToken: a.AccessToken})
	ok(t, err)
	for _, tok := range []*types.AuthenticationResultType{a, b} {
		_, err = e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: tok.AccessToken})
		wantErr(t, err, "NotAuthorizedException", "revoked")
	}
	// New sign-ins work.
	e.signIn(t, aws.ToString(c.ClientId), "r@example.test", strong)

	// A disabled user's tokens stop working and they can't sign in.
	res = e.signIn(t, aws.ToString(c.ClientId), "r@example.test", strong)
	_, err = e.idp.AdminDisableUser(e.ctx, &cidp.AdminDisableUserInput{UserPoolId: aws.String(poolID), Username: aws.String("r@example.test")})
	ok(t, err)
	_, err = e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: res.AccessToken})
	wantErr(t, err, "NotAuthorizedException", "User is disabled.")
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "r@example.test", "PASSWORD": strong}})
	wantErr(t, err, "NotAuthorizedException", "User is disabled.")
	_, err = e.idp.AdminEnableUser(e.ctx, &cidp.AdminEnableUserInput{UserPoolId: aws.String(poolID), Username: aws.String("r@example.test")})
	ok(t, err)
	e.signIn(t, aws.ToString(c.ClientId), "r@example.test", strong)
}

func TestTokenValidityUnits(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, func(in *cidp.CreateUserPoolClientInput) {
		in.AccessTokenValidity, in.IdTokenValidity, in.RefreshTokenValidity = aws.Int32(5), aws.Int32(10), 2
		in.TokenValidityUnits = &types.TokenValidityUnitsType{AccessToken: types.TimeUnitsTypeMinutes, IdToken: types.TimeUnitsTypeMinutes, RefreshToken: types.TimeUnitsTypeHours}
	})
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "v@example.test")
	res := e.signIn(t, aws.ToString(c.ClientId), "v@example.test", strong)
	if res.ExpiresIn != 300 {
		t.Errorf("ExpiresIn = %d", res.ExpiresIn)
	}
	id, access := e.verify(t, poolID, aws.ToString(res.IdToken)), e.verify(t, poolID, aws.ToString(res.AccessToken))
	if id["exp"].(float64)-id["iat"].(float64) != 600 || access["exp"].(float64)-access["iat"].(float64) != 300 {
		t.Errorf("lifetimes: id %v, access %v", id["exp"].(float64)-id["iat"].(float64), access["exp"].(float64)-access["iat"].(float64))
	}
	e.clock.Advance(3 * time.Hour)
	_, err := e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeRefreshTokenAuth,
		AuthParameters: map[string]string{"REFRESH_TOKEN": aws.ToString(res.RefreshToken)}})
	wantErr(t, err, "NotAuthorizedException", "Invalid Refresh Token")
}

func TestAdminCreatedUserMustChangePassword(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) {
		in.Schema = []types.SchemaAttributeType{{Name: aws.String("name"), Required: aws.Bool(true), AttributeDataType: types.AttributeDataTypeString}}
	})
	c := e.client(t, poolID, nil)
	email := "new@example.test"

	_, err := e.idp.AdminCreateUser(e.ctx, &cidp.AdminCreateUserInput{UserPoolId: aws.String(poolID), Username: aws.String("newbie"),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(email)}}})
	wantErr(t, err, "InvalidParameterException", "name: The attribute is required")

	created := must[*cidp.AdminCreateUserOutput](t)(e.idp.AdminCreateUser(e.ctx, &cidp.AdminCreateUserInput{UserPoolId: aws.String(poolID), Username: aws.String("newbie"),
		DesiredDeliveryMediums: []types.DeliveryMediumType{types.DeliveryMediumTypeEmail},
		UserAttributes:         []types.AttributeType{{Name: aws.String("email"), Value: aws.String(email)}, {Name: aws.String("name"), Value: aws.String("Newbie")}}}))
	if created.User.UserStatus != types.UserStatusTypeForceChangePassword || !created.User.Enabled || aws.ToString(created.User.Username) != "newbie" {
		t.Errorf("user = %+v", created.User)
	}
	msgs := e.outbox(t, email)
	if len(msgs) != 1 || msgs[0].Subject != "Your temporary password" || !strings.HasPrefix(msgs[0].Body, "Your username is newbie and temporary password is ") {
		t.Fatalf("invitation = %+v", msgs)
	}
	temp := msgs[0].Attributes["Code"]

	_, err = e.idp.AdminCreateUser(e.ctx, &cidp.AdminCreateUserInput{UserPoolId: aws.String(poolID), Username: aws.String("newbie"), MessageAction: types.MessageActionTypeSuppress,
		UserAttributes: []types.AttributeType{{Name: aws.String("name"), Value: aws.String("x")}}})
	wantErr(t, err, "UsernameExistsException", "User account already exists")

	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "newbie", "PASSWORD": "not-the-temp-Passw0rd!"}})
	wantErr(t, err, "NotAuthorizedException", "Incorrect username or password.")
	init := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "newbie", "PASSWORD": temp}}))
	if init.ChallengeName != types.ChallengeNameTypeNewPasswordRequired || init.AuthenticationResult != nil || aws.ToString(init.Session) == "" {
		t.Fatalf("InitiateAuth = %+v", init)
	}
	if init.ChallengeParameters["USER_ID_FOR_SRP"] != "newbie" || init.ChallengeParameters["requiredAttributes"] != "[]" ||
		!strings.Contains(init.ChallengeParameters["userAttributes"], `"email":"new@example.test"`) {
		t.Errorf("challenge parameters = %v", init.ChallengeParameters)
	}
	respond := func(pw string) (*cidp.RespondToAuthChallengeOutput, error) {
		return e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, ChallengeName: types.ChallengeNameTypeNewPasswordRequired,
			Session: init.Session, ChallengeResponses: map[string]string{"USERNAME": "newbie", "NEW_PASSWORD": pw}})
	}
	_, err = respond("short")
	wantErr(t, err, "InvalidPasswordException", "Password did not conform with policy: Password not long enough")
	_, err = respond("alllowercase1!")
	wantErr(t, err, "InvalidPasswordException", "Password did not conform with policy: Password must have uppercase characters")
	out, err := respond("Chosen-Passw0rd")
	ok(t, err)
	claims := e.verify(t, poolID, aws.ToString(out.AuthenticationResult.IdToken))
	if claims["cognito:username"] != "newbie" || claims["name"] != "Newbie" {
		t.Errorf("claims = %v", claims)
	}
	got := must[*cidp.AdminGetUserOutput](t)(e.idp.AdminGetUser(e.ctx, &cidp.AdminGetUserInput{UserPoolId: aws.String(poolID), Username: aws.String("newbie")}))
	if got.UserStatus != types.UserStatusTypeConfirmed {
		t.Errorf("status = %s", got.UserStatus)
	}
	e.signIn(t, aws.ToString(c.ClientId), "newbie", "Chosen-Passw0rd")
	// The temporary password is gone.
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "newbie", "PASSWORD": temp}})
	wantErr(t, err, "NotAuthorizedException", "Incorrect username or password.")
}

func TestTemporaryPasswordExpires(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) {
		in.Policies = &types.UserPoolPolicyType{PasswordPolicy: &types.PasswordPolicyType{MinimumLength: aws.Int32(8), TemporaryPasswordValidityDays: 2}}
	})
	c := e.client(t, poolID, nil)
	ok(t, func() error {
		_, err := e.idp.AdminCreateUser(e.ctx, &cidp.AdminCreateUserInput{UserPoolId: aws.String(poolID), Username: aws.String("slow"), TemporaryPassword: aws.String("Temp-Passw0rd"),
			MessageAction: types.MessageActionTypeSuppress})
		return err
	}())
	if len(e.outbox(t, "slow")) != 0 {
		t.Error("a suppressed invitation was sent")
	}
	e.clock.Advance(49 * time.Hour)
	_, err := e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "slow", "PASSWORD": "Temp-Passw0rd"}})
	wantErr(t, err, "NotAuthorizedException", "Temporary password has expired and must be reset by an administrator.")
	// An administrator can set a new one.
	_, err = e.idp.AdminSetUserPassword(e.ctx, &cidp.AdminSetUserPasswordInput{UserPoolId: aws.String(poolID), Username: aws.String("slow"), Password: aws.String(strong), Permanent: true})
	ok(t, err)
	e.signIn(t, aws.ToString(c.ClientId), "slow", strong)
}

func TestForgotChangeAndResetPassword(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, nil)
	email := "f@example.test"
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), email)
	// SignUp's confirmation marked the email verified through AdminConfirmSignUp? No:
	// the attribute is still unverified, so recovery has nowhere to send a code.
	_, err := e.idp.ForgotPassword(e.ctx, &cidp.ForgotPasswordInput{ClientId: c.ClientId, Username: aws.String(email)})
	wantErr(t, err, "InvalidParameterException", "no registered/verified email or phone_number")
	_, err = e.idp.AdminUpdateUserAttributes(e.ctx, &cidp.AdminUpdateUserAttributesInput{UserPoolId: aws.String(poolID), Username: aws.String(email),
		UserAttributes: []types.AttributeType{{Name: aws.String("email_verified"), Value: aws.String("true")}}})
	ok(t, err)

	before := len(e.outbox(t, email))
	out, err := e.idp.ForgotPassword(e.ctx, &cidp.ForgotPasswordInput{ClientId: c.ClientId, Username: aws.String(email)})
	ok(t, err)
	if aws.ToString(out.CodeDeliveryDetails.Destination) != "f***@e***.test" {
		t.Errorf("destination = %s", aws.ToString(out.CodeDeliveryDetails.Destination))
	}
	if len(e.outbox(t, email)) != before+1 {
		t.Fatal("no reset code was sent")
	}
	reset := e.lastCode(t, email)
	_, err = e.idp.ConfirmForgotPassword(e.ctx, &cidp.ConfirmForgotPasswordInput{ClientId: c.ClientId, Username: aws.String(email), ConfirmationCode: aws.String(reset), Password: aws.String("weak")})
	wantErr(t, err, "InvalidPasswordException", "Password not long enough")
	// A rejected password doesn't use the code up.
	_, err = e.idp.ConfirmForgotPassword(e.ctx, &cidp.ConfirmForgotPasswordInput{ClientId: c.ClientId, Username: aws.String(email), ConfirmationCode: aws.String(reset), Password: aws.String("Brand-New1!")})
	ok(t, err)
	_, err = e.idp.ConfirmForgotPassword(e.ctx, &cidp.ConfirmForgotPasswordInput{ClientId: c.ClientId, Username: aws.String(email), ConfirmationCode: aws.String(reset), Password: aws.String("Brand-New1!")})
	wantErr(t, err, "ExpiredCodeException", "")
	res := e.signIn(t, aws.ToString(c.ClientId), email, "Brand-New1!")

	_, err = e.idp.ChangePassword(e.ctx, &cidp.ChangePasswordInput{AccessToken: res.AccessToken, PreviousPassword: aws.String("wrong"), ProposedPassword: aws.String("Another-1Pass")})
	wantErr(t, err, "NotAuthorizedException", "Incorrect username or password.")
	_, err = e.idp.ChangePassword(e.ctx, &cidp.ChangePasswordInput{AccessToken: res.AccessToken, PreviousPassword: aws.String("Brand-New1!"), ProposedPassword: aws.String("nodigits-Pass")})
	wantErr(t, err, "InvalidPasswordException", "Password must have numeric characters")
	_, err = e.idp.ChangePassword(e.ctx, &cidp.ChangePasswordInput{AccessToken: res.AccessToken, PreviousPassword: aws.String("Brand-New1!"), ProposedPassword: aws.String("Another-1Pass")})
	ok(t, err)
	e.signIn(t, aws.ToString(c.ClientId), email, "Another-1Pass")

	// An administrator forces a reset: sign-in is refused until it's done.
	_, err = e.idp.AdminResetUserPassword(e.ctx, &cidp.AdminResetUserPasswordInput{UserPoolId: aws.String(poolID), Username: aws.String(email)})
	ok(t, err)
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": email, "PASSWORD": "Another-1Pass"}})
	wantErr(t, err, "PasswordResetRequiredException", "Password reset required for the user")
	got := must[*cidp.AdminGetUserOutput](t)(e.idp.AdminGetUser(e.ctx, &cidp.AdminGetUserInput{UserPoolId: aws.String(poolID), Username: aws.String(email)}))
	if got.UserStatus != types.UserStatusTypeResetRequired {
		t.Errorf("status = %s", got.UserStatus)
	}
	_, err = e.idp.ConfirmForgotPassword(e.ctx, &cidp.ConfirmForgotPasswordInput{ClientId: c.ClientId, Username: aws.String(email), ConfirmationCode: aws.String(e.lastCode(t, email)), Password: aws.String("Fresh-Start-1")})
	ok(t, err)
	e.signIn(t, aws.ToString(c.ClientId), email, "Fresh-Start-1")
}

func TestUserMessagesGoToTheOutboxFilter(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "users", nil)
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "o@example.test")
	// The service is an outbox the console lists, under the name "cognito".
	var box awslocal.Outbox = e.svc
	msgs := must[[]awslocal.OutboxMessage](t)(box.Messages(e.ctx, account, region, awslocal.MessageFilter{Service: "cognito", Kind: "email"}))
	if len(msgs) != 1 || msgs[0].Service != "cognito" || msgs[0].Source == "" || msgs[0].Destination != "o@example.test" {
		t.Fatalf("messages = %+v", msgs)
	}
	if got := must[[]awslocal.OutboxMessage](t)(box.Messages(e.ctx, account, region, awslocal.MessageFilter{Service: "ses"})); len(got) != 0 {
		t.Errorf("filtering for another service gave %d messages", len(got))
	}
	ok(t, box.ClearMessages(e.ctx, account, region))
	if got := e.outbox(t, "o@example.test"); len(got) != 0 {
		t.Errorf("%d messages left after clearing", len(got))
	}
}

func secretHash(c *types.UserPoolClientType, username string) string {
	return cognitoSecretHash(aws.ToString(c.ClientSecret), username, aws.ToString(c.ClientId))
}
