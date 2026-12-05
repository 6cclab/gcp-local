package cognito_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
)

func obj(m map[string]any, key string) map[string]any {
	v, _ := m[key].(map[string]any)
	return v
}

func TestPreSignUpAutoConfirmsAndPostConfirmationRuns(t *testing.T) {
	e := start(t)
	pre := e.lambda.respond("pre-signup", map[string]any{"autoConfirmUser": true, "autoVerifyEmail": true})
	post := e.lambda.respond("post-confirm", map[string]any{})
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) {
		in.LambdaConfig = &types.LambdaConfigType{PreSignUp: aws.String(pre), PostConfirmation: aws.String(post)}
	})
	c := e.client(t, poolID, nil)
	email := "auto@example.test"
	out, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String(email), Password: aws.String(strong),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(email)}},
		ValidationData: []types.AttributeType{{Name: aws.String("invite"), Value: aws.String("abc")}},
		ClientMetadata: map[string]string{"source": "test"}})
	ok(t, err)
	if !out.UserConfirmed || out.CodeDeliveryDetails != nil {
		t.Fatalf("SignUp = %+v", out)
	}
	if len(e.outbox(t, email)) != 0 {
		t.Error("an auto-confirmed user got a code")
	}
	events := e.lambda.called("PreSignUp_SignUp")
	if len(events) != 1 {
		t.Fatalf("PreSignUp ran %d times", len(events))
	}
	ev := events[0]
	req := obj(ev, "request")
	if ev["version"] != "1" || ev["region"] != region || ev["userPoolId"] != poolID || ev["userName"] != email ||
		obj(ev, "callerContext")["clientId"] != aws.ToString(c.ClientId) || obj(req, "userAttributes")["email"] != email ||
		obj(req, "validationData")["invite"] != "abc" || obj(req, "clientMetadata")["source"] != "test" || ev["response"] == nil {
		t.Errorf("PreSignUp event = %v", ev)
	}
	posts := e.lambda.called("PostConfirmation_ConfirmSignUp")
	if len(posts) != 1 || obj(obj(posts[0], "request"), "userAttributes")["cognito:user_status"] != "CONFIRMED" {
		t.Errorf("PostConfirmation events = %v", posts)
	}
	res := e.signIn(t, aws.ToString(c.ClientId), email, strong)
	if claims := e.verify(t, poolID, aws.ToString(res.IdToken)); claims["email_verified"] != true {
		t.Errorf("claims = %v", claims)
	}
}

func TestTriggerErrorFailsTheCall(t *testing.T) {
	e := start(t)
	pre := e.lambda.on("pre-signup", func(ev map[string]any) (map[string]any, error) {
		if strings.HasSuffix(obj(obj(ev, "request"), "userAttributes")["email"].(string), "@blocked.test") {
			return nil, errors.New("Sign-ups from blocked.test aren't allowed")
		}
		return nil, nil
	})
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) {
		in.LambdaConfig = &types.LambdaConfigType{PreSignUp: aws.String(pre)}
	})
	c := e.client(t, poolID, nil)
	_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String("x@blocked.test"), Password: aws.String(strong),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String("x@blocked.test")}}})
	wantErr(t, err, "UserLambdaValidationException", "PreSignUp failed with error")
	if !strings.Contains(message(err), "blocked.test aren't allowed") {
		t.Errorf("message = %s", message(err))
	}
	_, err = e.idp.AdminGetUser(e.ctx, &cidp.AdminGetUserInput{UserPoolId: aws.String(poolID), Username: aws.String("x@blocked.test")})
	wantErr(t, err, "UserNotFoundException", "")
	// A function that doesn't exist is a trigger failure too.
	poolID = e.pool(t, "broken", func(in *cidp.CreateUserPoolInput) {
		in.LambdaConfig = &types.LambdaConfigType{PreSignUp: aws.String("arn:aws:lambda:us-east-1:000000000000:function:missing")}
	})
	c = e.client(t, poolID, nil)
	_, err = e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String("y"), Password: aws.String(strong)})
	wantErr(t, err, "UserLambdaValidationException", "PreSignUp failed with error")
}

func TestPreTokenGenerationV1AddsOverridesAndSuppressesClaims(t *testing.T) {
	e := start(t)
	pre := e.lambda.on("pre-token", func(ev map[string]any) (map[string]any, error) {
		return map[string]any{"claimsOverrideDetails": map[string]any{
			"claimsToAddOrOverride": map[string]any{"tenant": "acme", "email": "masked@example.test", "sub": "forged", "aud": "forged"},
			"claimsToSuppress":      []any{"email_verified", "iss"},
		}}, nil
	})
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) {
		in.LambdaConfig = &types.LambdaConfigType{PreTokenGeneration: aws.String(pre)}
	})
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "tok@example.test")
	res := e.signIn(t, aws.ToString(c.ClientId), "tok@example.test", strong)
	id := e.verify(t, poolID, aws.ToString(res.IdToken))
	if id["tenant"] != "acme" || id["email"] != "masked@example.test" {
		t.Errorf("ID token = %v", id)
	}
	if _, has := id["email_verified"]; has {
		t.Error("email_verified wasn't suppressed")
	}
	if id["sub"] == "forged" || id["aud"] != aws.ToString(c.ClientId) {
		t.Errorf("a protected claim changed: sub=%v aud=%v", id["sub"], id["aud"])
	}
	// Version 1 only changes the ID token.
	access := e.verify(t, poolID, aws.ToString(res.AccessToken))
	if access["tenant"] != nil {
		t.Errorf("access token = %v", access)
	}
	ev := e.lambda.called("TokenGeneration_Authentication")[0]
	if ev["version"] != "1" || obj(obj(ev, "request"), "userAttributes")["email"] != "tok@example.test" || obj(obj(ev, "request"), "groupConfiguration") == nil {
		t.Errorf("event = %v", ev)
	}

	// A refresh runs the trigger again with its own source.
	_, err := e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeRefreshTokenAuth,
		AuthParameters: map[string]string{"REFRESH_TOKEN": aws.ToString(res.RefreshToken)}})
	ok(t, err)
	if len(e.lambda.called("TokenGeneration_RefreshTokens")) != 1 {
		t.Error("PreTokenGeneration didn't run for the refresh")
	}
}

func TestPreTokenGenerationV2ChangesAccessTokenAndScopes(t *testing.T) {
	e := start(t)
	pre := e.lambda.on("pre-token-2", func(ev map[string]any) (map[string]any, error) {
		return map[string]any{"claimsAndScopeOverrideDetails": map[string]any{
			"idTokenGeneration":     map[string]any{"claimsToAddOrOverride": map[string]any{"tier": "gold"}},
			"accessTokenGeneration": map[string]any{"claimsToAddOrOverride": map[string]any{"permissions": []any{"read", "write"}}, "scopesToAdd": []any{"orders/read"}},
			"groupOverrideDetails":  map[string]any{"groupsToOverride": []any{"from-lambda"}},
		}}, nil
	})
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) {
		in.LambdaConfig = &types.LambdaConfigType{PreTokenGenerationConfig: &types.PreTokenGenerationVersionConfigType{LambdaArn: aws.String(pre), LambdaVersion: types.PreTokenGenerationLambdaVersionTypeV20}}
	})
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "v2@example.test")
	res := e.signIn(t, aws.ToString(c.ClientId), "v2@example.test", strong)
	id, access := e.verify(t, poolID, aws.ToString(res.IdToken)), e.verify(t, poolID, aws.ToString(res.AccessToken))
	if id["tier"] != "gold" || access["tier"] != nil {
		t.Errorf("ID token = %v", id)
	}
	if perms, _ := access["permissions"].([]any); len(perms) != 2 || access["scope"] != "aws.cognito.signin.user.admin orders/read" {
		t.Errorf("access token = %v", access)
	}
	if g, _ := id["cognito:groups"].([]any); len(g) != 1 || g[0] != "from-lambda" {
		t.Errorf("groups = %v", id["cognito:groups"])
	}
	ev := e.lambda.called("TokenGeneration_Authentication")[0]
	if ev["version"] != "2" || obj(ev, "request")["scopes"] == nil {
		t.Errorf("event = %v", ev)
	}
}

func TestCustomMessageChangesTheOutboxText(t *testing.T) {
	e := start(t)
	custom := e.lambda.on("custom-message", func(ev map[string]any) (map[string]any, error) {
		req := obj(ev, "request")
		if req["codeParameter"] != "{####}" || req["usernameParameter"] != "{username}" {
			return nil, errors.New("no placeholders")
		}
		return map[string]any{"emailSubject": "Welcome to Acme", "emailMessage": "Hi {username}, your code is {####}.", "smsMessage": "Acme code {####}"}, nil
	})
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) {
		in.LambdaConfig = &types.LambdaConfigType{CustomMessage: aws.String(custom)}
	})
	c := e.client(t, poolID, nil)
	email := "custom@example.test"
	_, err := e.idp.SignUp(e.ctx, &cidp.SignUpInput{ClientId: c.ClientId, Username: aws.String(email), Password: aws.String(strong),
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(email)}}})
	ok(t, err)
	msgs := e.outbox(t, email)
	if len(msgs) != 1 || msgs[0].Subject != "Welcome to Acme" || msgs[0].Body != "Hi "+email+", your code is "+msgs[0].Attributes["Code"]+"." {
		t.Fatalf("outbox = %+v", msgs)
	}
	if len(e.lambda.called("CustomMessage_SignUp")) != 1 {
		t.Error("CustomMessage_SignUp didn't run")
	}
	// Each reason has its own source.
	_, err = e.idp.ResendConfirmationCode(e.ctx, &cidp.ResendConfirmationCodeInput{ClientId: c.ClientId, Username: aws.String(email)})
	ok(t, err)
	_, err = e.idp.AdminConfirmSignUp(e.ctx, &cidp.AdminConfirmSignUpInput{UserPoolId: aws.String(poolID), Username: aws.String(email)})
	ok(t, err)
	_, err = e.idp.AdminUpdateUserAttributes(e.ctx, &cidp.AdminUpdateUserAttributesInput{UserPoolId: aws.String(poolID), Username: aws.String(email), UserAttributes: []types.AttributeType{{Name: aws.String("email_verified"), Value: aws.String("true")}}})
	ok(t, err)
	_, err = e.idp.ForgotPassword(e.ctx, &cidp.ForgotPasswordInput{ClientId: c.ClientId, Username: aws.String(email)})
	ok(t, err)
	for _, source := range []string{"CustomMessage_ResendCode", "CustomMessage_ForgotPassword"} {
		if len(e.lambda.called(source)) != 1 {
			t.Errorf("%s ran %d times", source, len(e.lambda.called(source)))
		}
	}
	_, err = e.idp.AdminCreateUser(e.ctx, &cidp.AdminCreateUserInput{UserPoolId: aws.String(poolID), Username: aws.String("invited"),
		DesiredDeliveryMediums: []types.DeliveryMediumType{"EMAIL"}, UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String("inv@example.test")}}})
	ok(t, err)
	if len(e.lambda.called("CustomMessage_AdminCreateUser")) != 1 {
		t.Error("CustomMessage_AdminCreateUser didn't run")
	}
	if got := e.outbox(t, "inv@example.test")[0]; got.Subject != "Welcome to Acme" || !strings.HasPrefix(got.Body, "Hi invited, your code is ") {
		t.Errorf("invitation = %+v", got)
	}
}

func TestPreAndPostAuthenticationTriggers(t *testing.T) {
	e := start(t)
	deny := false
	pre := e.lambda.on("pre-auth", func(ev map[string]any) (map[string]any, error) {
		if deny {
			return nil, errors.New("Maintenance window")
		}
		return nil, nil
	})
	post := e.lambda.respond("post-auth", map[string]any{})
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) {
		in.LambdaConfig = &types.LambdaConfigType{PreAuthentication: aws.String(pre), PostAuthentication: aws.String(post)}
	})
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "pa@example.test")
	e.signIn(t, aws.ToString(c.ClientId), "pa@example.test", strong)
	if len(e.lambda.called("PreAuthentication_Authentication")) != 1 || len(e.lambda.called("PostAuthentication_Authentication")) != 1 {
		t.Error("the sign-in didn't run both triggers once")
	}
	if ev := e.lambda.called("PostAuthentication_Authentication")[0]; obj(ev, "request")["newDeviceUsed"] != false {
		t.Errorf("PostAuthentication event = %v", ev)
	}
	deny = true
	_, err := e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "pa@example.test", "PASSWORD": strong}})
	wantErr(t, err, "UserLambdaValidationException", "PreAuthentication failed with error Maintenance window.")
	if len(e.lambda.called("PostAuthentication_Authentication")) != 1 {
		t.Error("PostAuthentication ran for a refused sign-in")
	}
}

func TestUserMigrationTrigger(t *testing.T) {
	e := start(t)
	var gotPassword string
	migrate := e.lambda.on("migrate", func(ev map[string]any) (map[string]any, error) {
		req := obj(ev, "request")
		if ev["userName"] != "legacy@example.test" {
			return nil, nil // not a legacy user: the function leaves the response empty
		}
		gotPassword, _ = req["password"].(string)
		if gotPassword != "Legacy-Passw0rd" {
			return nil, errors.New("Bad password")
		}
		return map[string]any{"userAttributes": map[string]any{"email": "legacy@example.test", "email_verified": "true", "name": "Legacy"}, "messageAction": "SUPPRESS"}, nil
	})
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) {
		in.LambdaConfig = &types.LambdaConfigType{UserMigration: aws.String(migrate)}
	})
	c := e.client(t, poolID, nil)
	_, err := e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "nobody@example.test", "PASSWORD": strong}})
	wantErr(t, err, "UserNotFoundException", "")
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "legacy@example.test", "PASSWORD": "Wrong-Passw0rd"}})
	wantErr(t, err, "UserLambdaValidationException", "Bad password")
	res := e.signIn(t, aws.ToString(c.ClientId), "legacy@example.test", "Legacy-Passw0rd")
	if claims := e.verify(t, poolID, aws.ToString(res.IdToken)); claims["name"] != "Legacy" || claims["email_verified"] != true {
		t.Errorf("claims = %v", claims)
	}
	if ev := e.lambda.called("UserMigration_Authentication"); len(ev) != 3 {
		t.Errorf("UserMigration ran %d times, want one per unknown sign-in", len(ev))
	}
	got := must[*cidp.AdminGetUserOutput](t)(e.idp.AdminGetUser(e.ctx, &cidp.AdminGetUserInput{UserPoolId: aws.String(poolID), Username: aws.String("legacy@example.test")}))
	if got.UserStatus != types.UserStatusTypeConfirmed {
		t.Errorf("status = %s", got.UserStatus)
	}
	// The user exists now: the next sign-in doesn't call the function.
	e.signIn(t, aws.ToString(c.ClientId), "legacy@example.test", "Legacy-Passw0rd")
	if ev := e.lambda.called("UserMigration_Authentication"); len(ev) != 3 {
		t.Errorf("UserMigration ran again: %d calls", len(ev))
	}
}

func TestCustomAuthChallenge(t *testing.T) {
	e := start(t)
	define := e.lambda.on("define", func(ev map[string]any) (map[string]any, error) {
		session, _ := obj(ev, "request")["session"].([]any)
		switch last := map[string]any{}; {
		case len(session) == 0:
			return map[string]any{"challengeName": "CUSTOM_CHALLENGE", "issueTokens": false, "failAuthentication": false}, nil
		case func() bool {
			last, _ = session[len(session)-1].(map[string]any)
			return last["challengeResult"] == true
		}():
			return map[string]any{"issueTokens": true, "failAuthentication": false}, nil
		case len(session) >= 3:
			return map[string]any{"issueTokens": false, "failAuthentication": true}, nil
		}
		return map[string]any{"challengeName": "CUSTOM_CHALLENGE", "issueTokens": false, "failAuthentication": false}, nil
	})
	create := e.lambda.on("create", func(ev map[string]any) (map[string]any, error) {
		return map[string]any{"publicChallengeParameters": map[string]any{"question": "What is 2 + 2?"},
			"privateChallengeParameters": map[string]any{"answer": "4"}, "challengeMetadata": "arithmetic"}, nil
	})
	verify := e.lambda.on("verify", func(ev map[string]any) (map[string]any, error) {
		req := obj(ev, "request")
		return map[string]any{"answerCorrect": req["challengeAnswer"] == obj(req, "privateChallengeParameters")["answer"]}, nil
	})
	poolID := e.pool(t, "users", func(in *cidp.CreateUserPoolInput) {
		in.LambdaConfig = &types.LambdaConfigType{DefineAuthChallenge: aws.String(define), CreateAuthChallenge: aws.String(create), VerifyAuthChallengeResponse: aws.String(verify)}
	})
	c := e.client(t, poolID, nil)
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), "quiz@example.test")

	start := func() *cidp.InitiateAuthOutput {
		out := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeCustomAuth,
			AuthParameters: map[string]string{"USERNAME": "quiz@example.test"}}))
		if out.ChallengeName != types.ChallengeNameTypeCustomChallenge || out.ChallengeParameters["question"] != "What is 2 + 2?" || out.ChallengeParameters["USERNAME"] != "quiz@example.test" {
			t.Fatalf("InitiateAuth = %+v", out)
		}
		return out
	}
	answer := func(session *string, a string) (*cidp.RespondToAuthChallengeOutput, error) {
		return e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, ChallengeName: types.ChallengeNameTypeCustomChallenge,
			Session: session, ChallengeResponses: map[string]string{"USERNAME": "quiz@example.test", "ANSWER": a}})
	}
	// A wrong answer asks again; the right one issues tokens.
	out, err := answer(start().Session, "5")
	ok(t, err)
	if out.ChallengeName != types.ChallengeNameTypeCustomChallenge {
		t.Fatalf("after a wrong answer: %+v", out)
	}
	out, err = answer(out.Session, "4")
	ok(t, err)
	if out.AuthenticationResult == nil {
		t.Fatalf("after the right answer: %+v", out)
	}
	e.verify(t, poolID, aws.ToString(out.AuthenticationResult.IdToken))
	// The trigger saw the history of the rounds.
	defines := e.lambda.called("DefineAuthChallenge_Authentication")
	last := obj(defines[len(defines)-1], "request")["session"].([]any)
	if len(last) != 2 || last[0].(map[string]any)["challengeResult"] != false || last[1].(map[string]any)["challengeResult"] != true ||
		last[1].(map[string]any)["challengeName"] != "CUSTOM_CHALLENGE" || last[1].(map[string]any)["challengeMetadata"] != "arithmetic" {
		t.Errorf("session history = %v", last)
	}
	// Three wrong answers fail the sign-in.
	out, err = answer(start().Session, "1")
	ok(t, err)
	out, err = answer(out.Session, "2")
	ok(t, err)
	_, err = answer(out.Session, "3")
	wantErr(t, err, "NotAuthorizedException", "Incorrect username or password.")
	// The client has to allow custom auth.
	off := e.client(t, poolID, func(in *cidp.CreateUserPoolClientInput) {
		in.ExplicitAuthFlows = []types.ExplicitAuthFlowsType{"ALLOW_USER_PASSWORD_AUTH", "ALLOW_REFRESH_TOKEN_AUTH"}
	})
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: off.ClientId, AuthFlow: types.AuthFlowTypeCustomAuth, AuthParameters: map[string]string{"USERNAME": "quiz@example.test"}})
	wantErr(t, err, "InvalidParameterException", "CUSTOM_AUTH flow not enabled for this client")
	// A pool without the triggers says so.
	bare := e.pool(t, "bare", nil)
	bc := e.client(t, bare, nil)
	e.confirmedUser(t, bare, aws.ToString(bc.ClientId), "q@example.test")
	_, err = e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: bc.ClientId, AuthFlow: types.AuthFlowTypeCustomAuth, AuthParameters: map[string]string{"USERNAME": "q@example.test"}})
	wantErr(t, err, "InvalidParameterException", "Custom auth lambda trigger is not configured for the user pool.")
}
