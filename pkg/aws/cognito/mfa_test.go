package cognito_test

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
)

func (e *env) mfaPool(t *testing.T, mode types.UserPoolMfaType) (poolID string, c *types.UserPoolClientType) {
	t.Helper()
	poolID = e.pool(t, "mfa", func(in *cidp.CreateUserPoolInput) { in.MfaConfiguration = mode })
	_, err := e.idp.SetUserPoolMfaConfig(e.ctx, &cidp.SetUserPoolMfaConfigInput{UserPoolId: aws.String(poolID), MfaConfiguration: mode,
		SoftwareTokenMfaConfiguration: &types.SoftwareTokenMfaConfigType{Enabled: true}})
	ok(t, err)
	return poolID, e.client(t, poolID, nil)
}

// A pool created without MFA settings reports none, as Cognito does:
// an empty SoftwareTokenMfaConfiguration made every Terraform plan drift.
func TestMFAConfigOfAPlainPool(t *testing.T) {
	e := start(t)
	pool := must[*cidp.CreateUserPoolOutput](t)(e.idp.CreateUserPool(e.ctx, &cidp.CreateUserPoolInput{PoolName: aws.String("plain")}))
	cfg := must[*cidp.GetUserPoolMfaConfigOutput](t)(e.idp.GetUserPoolMfaConfig(e.ctx, &cidp.GetUserPoolMfaConfigInput{UserPoolId: pool.UserPool.Id}))
	if cfg.MfaConfiguration != types.UserPoolMfaTypeOff || cfg.SoftwareTokenMfaConfiguration != nil || cfg.SmsMfaConfiguration != nil {
		t.Errorf("MFA config of a plain pool = %+v", cfg)
	}
}

func TestTOTPMFA(t *testing.T) {
	e := start(t)
	poolID, c := e.mfaPool(t, types.UserPoolMfaTypeOptional)
	cfg := must[*cidp.GetUserPoolMfaConfigOutput](t)(e.idp.GetUserPoolMfaConfig(e.ctx, &cidp.GetUserPoolMfaConfigInput{UserPoolId: aws.String(poolID)}))
	if cfg.MfaConfiguration != types.UserPoolMfaTypeOptional || !cfg.SoftwareTokenMfaConfiguration.Enabled {
		t.Errorf("MFA config = %+v", cfg)
	}
	email := "totp@example.test"
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), email)
	res := e.signIn(t, aws.ToString(c.ClientId), email, strong) // MFA is optional and the user hasn't enabled it

	secret := aws.ToString(must[*cidp.AssociateSoftwareTokenOutput](t)(e.idp.AssociateSoftwareToken(e.ctx, &cidp.AssociateSoftwareTokenInput{AccessToken: res.AccessToken})).SecretCode)
	if len(secret) != 32 {
		t.Errorf("secret %q is %d characters", secret, len(secret))
	}
	// Enabling it needs a verified secret.
	_, err := e.idp.SetUserMFAPreference(e.ctx, &cidp.SetUserMFAPreferenceInput{AccessToken: res.AccessToken,
		SoftwareTokenMfaSettings: &types.SoftwareTokenMfaSettingsType{Enabled: true, PreferredMfa: true}})
	wantErr(t, err, "InvalidParameterException", "SOFTWARE_TOKEN_MFA")
	_, err = e.idp.VerifySoftwareToken(e.ctx, &cidp.VerifySoftwareTokenInput{AccessToken: res.AccessToken, UserCode: aws.String("000000")})
	wantErr(t, err, "EnableSoftwareTokenMFAException", "Code mismatch")
	verified := must[*cidp.VerifySoftwareTokenOutput](t)(e.idp.VerifySoftwareToken(e.ctx, &cidp.VerifySoftwareTokenInput{AccessToken: res.AccessToken, UserCode: aws.String(testTOTP(secret, e.clock.Now()))}))
	if verified.Status != types.VerifySoftwareTokenResponseTypeSuccess {
		t.Errorf("status = %s", verified.Status)
	}
	_, err = e.idp.SetUserMFAPreference(e.ctx, &cidp.SetUserMFAPreferenceInput{AccessToken: res.AccessToken,
		SoftwareTokenMfaSettings: &types.SoftwareTokenMfaSettingsType{Enabled: true, PreferredMfa: true}})
	ok(t, err)
	user := must[*cidp.GetUserOutput](t)(e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: res.AccessToken}))
	if aws.ToString(user.PreferredMfaSetting) != "SOFTWARE_TOKEN_MFA" || len(user.UserMFASettingList) != 1 || user.UserMFASettingList[0] != "SOFTWARE_TOKEN_MFA" {
		t.Errorf("GetUser MFA = %v %v", aws.ToString(user.PreferredMfaSetting), user.UserMFASettingList)
	}

	// The next sign-in is challenged.
	e.clock.Advance(time.Minute)
	init := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": email, "PASSWORD": strong}}))
	if init.ChallengeName != types.ChallengeNameTypeSoftwareTokenMfa || init.AuthenticationResult != nil {
		t.Fatalf("InitiateAuth = %+v", init)
	}
	respond := func(code string) (*cidp.RespondToAuthChallengeOutput, error) {
		return e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, ChallengeName: types.ChallengeNameTypeSoftwareTokenMfa,
			Session: init.Session, ChallengeResponses: map[string]string{"USERNAME": email, "SOFTWARE_TOKEN_MFA_CODE": code}})
	}
	_, err = respond("000000")
	wantErr(t, err, "CodeMismatchException", "")
	out, err := respond(testTOTP(secret, e.clock.Now()))
	ok(t, err)
	if out.AuthenticationResult == nil {
		t.Fatalf("no tokens: %+v", out)
	}
	// A code works once: replaying the one just used fails.
	init = must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": email, "PASSWORD": strong}}))
	_, err = respond(testTOTP(secret, e.clock.Now()))
	wantErr(t, err, "CodeMismatchException", "")
	e.clock.Advance(30 * time.Second)
	_, err = respond(testTOTP(secret, e.clock.Now()))
	ok(t, err)
	// A code from three steps ago is too old.
	init = must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": email, "PASSWORD": strong}}))
	old := testTOTP(secret, e.clock.Now())
	e.clock.Advance(90 * time.Second)
	_, err = respond(old)
	wantErr(t, err, "CodeMismatchException", "")
	// The admin API turns it off.
	_, err = e.idp.AdminSetUserMFAPreference(e.ctx, &cidp.AdminSetUserMFAPreferenceInput{UserPoolId: aws.String(poolID), Username: aws.String(email),
		SoftwareTokenMfaSettings: &types.SoftwareTokenMfaSettingsType{Enabled: false}})
	ok(t, err)
	e.signIn(t, aws.ToString(c.ClientId), email, strong)
}

func TestMFASetupChallengeWhenMFAIsRequired(t *testing.T) {
	e := start(t)
	poolID, c := e.mfaPool(t, types.UserPoolMfaTypeOn)
	email := "setup@example.test"
	e.confirmedUser(t, poolID, aws.ToString(c.ClientId), email)
	init := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": email, "PASSWORD": strong}}))
	if init.ChallengeName != types.ChallengeNameTypeMfaSetup || init.ChallengeParameters["MFAS_CAN_SETUP"] != `["SOFTWARE_TOKEN_MFA"]` {
		t.Fatalf("InitiateAuth = %+v", init)
	}
	respond := func() (*cidp.RespondToAuthChallengeOutput, error) {
		return e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, ChallengeName: types.ChallengeNameTypeMfaSetup,
			Session: init.Session, ChallengeResponses: map[string]string{"USERNAME": email}})
	}
	// The session has to prove the secret first.
	_, err := respond()
	wantErr(t, err, "InvalidParameterException", "")
	assoc := must[*cidp.AssociateSoftwareTokenOutput](t)(e.idp.AssociateSoftwareToken(e.ctx, &cidp.AssociateSoftwareTokenInput{Session: init.Session}))
	secret := aws.ToString(assoc.SecretCode)
	_, err = e.idp.VerifySoftwareToken(e.ctx, &cidp.VerifySoftwareTokenInput{Session: assoc.Session, UserCode: aws.String("000000")})
	wantErr(t, err, "EnableSoftwareTokenMFAException", "")
	ver := must[*cidp.VerifySoftwareTokenOutput](t)(e.idp.VerifySoftwareToken(e.ctx, &cidp.VerifySoftwareTokenInput{Session: assoc.Session, UserCode: aws.String(testTOTP(secret, e.clock.Now()))}))
	init.Session = ver.Session
	out, err := respond()
	ok(t, err)
	if out.AuthenticationResult == nil {
		t.Fatalf("no tokens: %+v", out)
	}
	e.verify(t, poolID, aws.ToString(out.AuthenticationResult.IdToken))
	// From now on sign-in asks for the code.
	e.clock.Advance(time.Minute)
	again := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": email, "PASSWORD": strong}}))
	if again.ChallengeName != types.ChallengeNameTypeSoftwareTokenMfa {
		t.Errorf("second sign-in challenge = %s", again.ChallengeName)
	}
}

func TestSMSMFACodeGoesToTheOutbox(t *testing.T) {
	e := start(t)
	poolID := e.pool(t, "sms", func(in *cidp.CreateUserPoolInput) {
		in.MfaConfiguration = types.UserPoolMfaTypeOptional
		in.SmsAuthenticationMessage = aws.String("Sign-in code: {####}")
	})
	c := e.client(t, poolID, nil)
	phone := "+15551234567"
	_, err := e.idp.AdminCreateUser(e.ctx, &cidp.AdminCreateUserInput{UserPoolId: aws.String(poolID), Username: aws.String("texty"), TemporaryPassword: aws.String(strong),
		MessageAction: types.MessageActionTypeSuppress, UserAttributes: []types.AttributeType{{Name: aws.String("phone_number"), Value: aws.String(phone)}, {Name: aws.String("phone_number_verified"), Value: aws.String("true")}}})
	ok(t, err)
	_, err = e.idp.AdminSetUserPassword(e.ctx, &cidp.AdminSetUserPasswordInput{UserPoolId: aws.String(poolID), Username: aws.String("texty"), Password: aws.String(strong), Permanent: true})
	ok(t, err)
	_, err = e.idp.AdminSetUserMFAPreference(e.ctx, &cidp.AdminSetUserMFAPreferenceInput{UserPoolId: aws.String(poolID), Username: aws.String("texty"),
		SMSMfaSettings: &types.SMSMfaSettingsType{Enabled: true, PreferredMfa: true}})
	ok(t, err)

	init := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "texty", "PASSWORD": strong}}))
	if init.ChallengeName != types.ChallengeNameTypeSmsMfa || init.ChallengeParameters["CODE_DELIVERY_DESTINATION"] != "+*******4567" || init.ChallengeParameters["CODE_DELIVERY_DELIVERY_MEDIUM"] != "SMS" {
		t.Fatalf("InitiateAuth = %+v", init)
	}
	msgs := e.outbox(t, phone)
	if len(msgs) != 1 || msgs[0].Kind != "sms" || msgs[0].Body != "Sign-in code: "+msgs[0].Attributes["Code"] {
		t.Fatalf("outbox = %+v", msgs)
	}
	respond := func(code string) (*cidp.RespondToAuthChallengeOutput, error) {
		return e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, ChallengeName: types.ChallengeNameTypeSmsMfa,
			Session: init.Session, ChallengeResponses: map[string]string{"USERNAME": "texty", "SMS_MFA_CODE": code}})
	}
	_, err = respond("000000")
	wantErr(t, err, "CodeMismatchException", "")
	e.clock.Advance(4 * time.Minute)
	_, err = respond(msgs[0].Attributes["Code"])
	wantErr(t, err, "NotAuthorizedException", "session is expired")

	init = must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "texty", "PASSWORD": strong}}))
	out, err := respond(e.outbox(t, phone)[0].Attributes["Code"])
	ok(t, err)
	if out.AuthenticationResult == nil {
		t.Fatal("no tokens")
	}
}

func TestSelectMFAType(t *testing.T) {
	e := start(t)
	poolID, c := e.mfaPool(t, types.UserPoolMfaTypeOptional)
	_, err := e.idp.AdminCreateUser(e.ctx, &cidp.AdminCreateUserInput{UserPoolId: aws.String(poolID), Username: aws.String("both"), TemporaryPassword: aws.String(strong),
		MessageAction: types.MessageActionTypeSuppress, UserAttributes: []types.AttributeType{{Name: aws.String("phone_number"), Value: aws.String("+15550001111")}, {Name: aws.String("phone_number_verified"), Value: aws.String("true")}}})
	ok(t, err)
	_, err = e.idp.AdminSetUserPassword(e.ctx, &cidp.AdminSetUserPasswordInput{UserPoolId: aws.String(poolID), Username: aws.String("both"), Password: aws.String(strong), Permanent: true})
	ok(t, err)
	// Enrol a software token through the access token.
	res := e.signIn(t, aws.ToString(c.ClientId), "both", strong)
	secret := aws.ToString(must[*cidp.AssociateSoftwareTokenOutput](t)(e.idp.AssociateSoftwareToken(e.ctx, &cidp.AssociateSoftwareTokenInput{AccessToken: res.AccessToken})).SecretCode)
	must[*cidp.VerifySoftwareTokenOutput](t)(e.idp.VerifySoftwareToken(e.ctx, &cidp.VerifySoftwareTokenInput{AccessToken: res.AccessToken, UserCode: aws.String(testTOTP(secret, e.clock.Now()))}))
	_, err = e.idp.SetUserMFAPreference(e.ctx, &cidp.SetUserMFAPreferenceInput{AccessToken: res.AccessToken,
		SoftwareTokenMfaSettings: &types.SoftwareTokenMfaSettingsType{Enabled: true}, SMSMfaSettings: &types.SMSMfaSettingsType{Enabled: true}})
	ok(t, err)
	e.clock.Advance(time.Minute)
	init := must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: types.AuthFlowTypeUserPasswordAuth,
		AuthParameters: map[string]string{"USERNAME": "both", "PASSWORD": strong}}))
	if init.ChallengeName != types.ChallengeNameTypeSelectMfaType || init.ChallengeParameters["MFAS_CAN_CHOOSE"] != `["SMS_MFA","SOFTWARE_TOKEN_MFA"]` {
		t.Fatalf("InitiateAuth = %+v", init)
	}
	next := must[*cidp.RespondToAuthChallengeOutput](t)(e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, ChallengeName: types.ChallengeNameTypeSelectMfaType,
		Session: init.Session, ChallengeResponses: map[string]string{"USERNAME": "both", "ANSWER": "SOFTWARE_TOKEN_MFA"}}))
	if next.ChallengeName != types.ChallengeNameTypeSoftwareTokenMfa {
		t.Fatalf("after choosing: %+v", next)
	}
	out := must[*cidp.RespondToAuthChallengeOutput](t)(e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{ClientId: c.ClientId, ChallengeName: types.ChallengeNameTypeSoftwareTokenMfa,
		Session: next.Session, ChallengeResponses: map[string]string{"USERNAME": "both", "SOFTWARE_TOKEN_MFA_CODE": testTOTP(secret, e.clock.Now())}}))
	if out.AuthenticationResult == nil {
		t.Fatal("no tokens")
	}
}
