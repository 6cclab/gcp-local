package cognito_test

import (
	"crypto/sha256"
	"encoding/base64"
	"math/big"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cidp "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	"github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"

	"github.com/6cclab/stackyard/pkg/aws/cognito"
)

func TestRememberedDeviceSkipsMFA(t *testing.T) {
	e := start(t)
	pool := e.pool(t, "devices", func(in *cidp.CreateUserPoolInput) {
		in.DeviceConfiguration = &types.DeviceConfigurationType{ChallengeRequiredOnNewDevice: true, DeviceOnlyRememberedOnUserPrompt: true}
		in.MfaConfiguration = "OPTIONAL"
	})
	c := e.client(t, pool, nil)
	user := "device@example.test"
	e.confirmedUser(t, pool, aws.ToString(c.ClientId), user)
	initial := e.signIn(t, aws.ToString(c.ClientId), user, strong)
	d := initial.NewDeviceMetadata
	if d == nil || aws.ToString(d.DeviceGroupKey) == "" {
		t.Fatalf("missing device metadata: %+v", d)
	}
	// Use a fixed device SRP verifier for this test's device password and salt.
	verifier := deviceVerifier(t, aws.ToString(d.DeviceGroupKey), aws.ToString(d.DeviceKey))
	confirmed := must[*cidp.ConfirmDeviceOutput](t)(e.idp.ConfirmDevice(e.ctx, &cidp.ConfirmDeviceInput{
		AccessToken: initial.AccessToken, DeviceKey: d.DeviceKey, DeviceName: aws.String("Test device"),
		DeviceSecretVerifierConfig: &types.DeviceSecretVerifierConfigType{PasswordVerifier: aws.String(verifier), Salt: aws.String("AQID")},
	}))
	if !confirmed.UserConfirmationNecessary {
		t.Fatal("expected an explicit remember-device choice")
	}
	_, err := e.idp.UpdateDeviceStatus(e.ctx, &cidp.UpdateDeviceStatusInput{AccessToken: initial.AccessToken, DeviceKey: d.DeviceKey, DeviceRememberedStatus: "remembered"})
	ok(t, err)
	_, err = e.idp.AdminUpdateUserAttributes(e.ctx, &cidp.AdminUpdateUserAttributesInput{UserPoolId: aws.String(pool), Username: aws.String(user),
		UserAttributes: []types.AttributeType{{Name: aws.String("phone_number"), Value: aws.String("+12025550123")}, {Name: aws.String("phone_number_verified"), Value: aws.String("true")}}})
	ok(t, err)
	_, err = e.idp.AdminSetUserMFAPreference(e.ctx, &cidp.AdminSetUserMFAPreferenceInput{UserPoolId: aws.String(pool), Username: aws.String(user),
		SMSMfaSettings: &types.SMSMfaSettingsType{Enabled: true, PreferredMfa: true}})
	ok(t, err)
	begin := func(key string) *cidp.InitiateAuthOutput {
		return must[*cidp.InitiateAuthOutput](t)(e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: "USER_PASSWORD_AUTH",
			AuthParameters: map[string]string{"USERNAME": user, "PASSWORD": strong, "DEVICE_KEY": key}}))
	}
	if out := begin(""); out.ChallengeName != "SMS_MFA" {
		t.Fatalf("new device challenge = %s", out.ChallengeName)
	}
	out := begin(aws.ToString(d.DeviceKey))
	if out.ChallengeName != "DEVICE_SRP_AUTH" {
		t.Fatalf("challenge = %s", out.ChallengeName)
	}
	srp := must[*cognito.SRPClient](t)(cognito.NewSRPClient("device_"+aws.ToString(d.DeviceGroupKey), rand.NewChaCha8([32]byte{12})))
	reply := func(kind string, session *string, values map[string]string) *cidp.RespondToAuthChallengeOutput {
		values["USERNAME"], values["DEVICE_KEY"] = user, aws.ToString(d.DeviceKey)
		return must[*cidp.RespondToAuthChallengeOutput](t)(e.idp.RespondToAuthChallenge(e.ctx, &cidp.RespondToAuthChallengeInput{
			ClientId: c.ClientId, ChallengeName: types.ChallengeNameType(kind), Session: session, ChallengeResponses: values,
		}))
	}
	proof := reply("DEVICE_SRP_AUTH", out.Session, map[string]string{"SRP_A": srp.SRPA()})
	if proof.ChallengeName != "DEVICE_PASSWORD_VERIFIER" {
		t.Fatalf("challenge = %s", proof.ChallengeName)
	}
	stamp := e.clock.Now().Format("Mon Jan 2 15:04:05 UTC 2006")
	sig := must[string](t)(srp.Respond(proof.ChallengeParameters, devicePassword, stamp))
	final := reply("DEVICE_PASSWORD_VERIFIER", proof.Session, map[string]string{"TIMESTAMP": stamp, "PASSWORD_CLAIM_SIGNATURE": sig,
		"PASSWORD_CLAIM_SECRET_BLOCK": proof.ChallengeParameters["SECRET_BLOCK"]})
	if final.AuthenticationResult == nil || final.AuthenticationResult.NewDeviceMetadata != nil {
		t.Fatalf("remembered sign-in = %+v", final)
	}
	list := must[*cidp.ListDevicesOutput](t)(e.idp.ListDevices(e.ctx, &cidp.ListDevicesInput{AccessToken: final.AuthenticationResult.AccessToken}))
	if len(list.Devices) != 1 || aws.ToString(list.Devices[0].DeviceKey) != aws.ToString(d.DeviceKey) {
		t.Fatalf("devices = %+v", list.Devices)
	}
	_, err = e.idp.ForgetDevice(e.ctx, &cidp.ForgetDeviceInput{AccessToken: final.AuthenticationResult.AccessToken, DeviceKey: d.DeviceKey})
	ok(t, err)
}

const devicePassword = "local-device-secret"

func TestThreatProtectionBlocksHighRisk(t *testing.T) {
	e := start(t)
	pool := e.pool(t, "threat", func(in *cidp.CreateUserPoolInput) {
		in.UserPoolTier = "PLUS"
		in.UserPoolAddOns = &types.UserPoolAddOnsType{AdvancedSecurityMode: "ENFORCED"}
	})
	c := e.client(t, pool, nil)
	username := "risk@example.test"
	e.confirmedUser(t, pool, aws.ToString(c.ClientId), username)
	auth := func(ip string) error {
		_, err := e.idp.InitiateAuth(e.ctx, &cidp.InitiateAuthInput{ClientId: c.ClientId, AuthFlow: "USER_PASSWORD_AUTH",
			UserContextData: &types.UserContextDataType{IpAddress: aws.String(ip)}, AuthParameters: map[string]string{"USERNAME": username, "PASSWORD": strong}})
		return err
	}
	ok(t, auth("192.0.2.1"))
	_, err := e.idp.SetRiskConfiguration(e.ctx, &cidp.SetRiskConfigurationInput{UserPoolId: aws.String(pool),
		AccountTakeoverRiskConfiguration: &types.AccountTakeoverRiskConfigurationType{
			Actions: &types.AccountTakeoverActionsType{HighAction: &types.AccountTakeoverActionType{EventAction: "BLOCK"}},
		}})
	ok(t, err)
	wantErr(t, auth("192.0.2.2"), "NotAuthorizedException", "blocked")
	ok(t, auth("192.0.2.1"))
	events := must[*cidp.AdminListUserAuthEventsOutput](t)(e.idp.AdminListUserAuthEvents(e.ctx, &cidp.AdminListUserAuthEventsInput{UserPoolId: aws.String(pool), Username: aws.String(username)}))
	if len(events.AuthEvents) != 3 || events.AuthEvents[1].EventResponse != "Fail" || events.AuthEvents[1].EventRisk.RiskLevel != "High" {
		t.Fatalf("events = %+v", events.AuthEvents)
	}
	_, err = e.idp.AdminUpdateAuthEventFeedback(e.ctx, &cidp.AdminUpdateAuthEventFeedbackInput{UserPoolId: aws.String(pool), Username: aws.String(username),
		EventId: events.AuthEvents[1].EventId, FeedbackValue: "Invalid"})
	ok(t, err)
}

func TestImportJob(t *testing.T) {
	e := start(t)
	pool := aws.String(e.pool(t, "imports", nil))
	header := must[*cidp.GetCSVHeaderOutput](t)(e.idp.GetCSVHeader(e.ctx, &cidp.GetCSVHeaderInput{UserPoolId: pool}))
	row := make([]string, len(header.CSVHeader))
	for i, col := range header.CSVHeader {
		row[i] = map[string]string{"cognito:username": "imported", "email": "import@example.test", "email_verified": "true", "cognito:mfa_enabled": "false"}[col]
	}
	job := must[*cidp.CreateUserImportJobOutput](t)(e.idp.CreateUserImportJob(e.ctx, &cidp.CreateUserImportJobInput{UserPoolId: pool, JobName: aws.String("users"),
		CloudWatchLogsRoleArn: aws.String("arn:aws:iam::000000000000:role/import")})).UserImportJob
	req := must[*http.Request](t)(http.NewRequest(http.MethodPut, aws.ToString(job.PreSignedUrl), strings.NewReader(strings.Join(header.CSVHeader, ",")+"\n"+strings.Join(row, ",")+"\n")))
	res := must[*http.Response](t)(http.DefaultClient.Do(req))
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	_, err := e.idp.StartUserImportJob(e.ctx, &cidp.StartUserImportJobInput{UserPoolId: pool, JobId: job.JobId})
	ok(t, err)
	e.svc.Tick(e.ctx)
	done := must[*cidp.DescribeUserImportJobOutput](t)(e.idp.DescribeUserImportJob(e.ctx, &cidp.DescribeUserImportJobInput{UserPoolId: pool, JobId: job.JobId})).UserImportJob
	if done.Status != "Succeeded" || done.ImportedUsers != 1 {
		t.Fatalf("import = %+v", done)
	}
	u := must[*cidp.AdminGetUserOutput](t)(e.idp.AdminGetUser(e.ctx, &cidp.AdminGetUserInput{UserPoolId: pool, Username: aws.String("imported")}))
	if u.UserStatus != "RESET_REQUIRED" {
		t.Fatalf("status = %s", u.UserStatus)
	}
}

func TestPasswordHistoryAndPendingEmail(t *testing.T) {
	e := start(t)
	pool := e.pool(t, "account", func(in *cidp.CreateUserPoolInput) {
		in.Policies = &types.UserPoolPolicyType{PasswordPolicy: &types.PasswordPolicyType{MinimumLength: aws.Int32(8), PasswordHistorySize: aws.Int32(2)}}
		in.UserAttributeUpdateSettings = &types.UserAttributeUpdateSettingsType{AttributesRequireVerificationBeforeUpdate: []types.VerifiedAttributeType{"email"}}
	})
	c := e.client(t, pool, nil)
	oldEmail, newEmail := "old@example.test", "new@example.test"
	e.confirmedUser(t, pool, aws.ToString(c.ClientId), oldEmail)
	token := e.signIn(t, aws.ToString(c.ClientId), oldEmail, strong).AccessToken
	change := func(old, new string) error {
		_, err := e.idp.ChangePassword(e.ctx, &cidp.ChangePasswordInput{AccessToken: token, PreviousPassword: aws.String(old), ProposedPassword: aws.String(new)})
		return err
	}
	ok(t, change(strong, "OtherPassw0rd!"))
	wantErr(t, change("OtherPassw0rd!", strong), "PasswordHistoryPolicyViolationException", "previously")
	updated := must[*cidp.UpdateUserAttributesOutput](t)(e.idp.UpdateUserAttributes(e.ctx, &cidp.UpdateUserAttributesInput{AccessToken: token,
		UserAttributes: []types.AttributeType{{Name: aws.String("email"), Value: aws.String(newEmail)}}}))
	if len(updated.CodeDeliveryDetailsList) != 1 {
		t.Fatalf("delivery = %+v", updated.CodeDeliveryDetailsList)
	}
	email := func() string {
		u := must[*cidp.GetUserOutput](t)(e.idp.GetUser(e.ctx, &cidp.GetUserInput{AccessToken: token}))
		for _, a := range u.UserAttributes {
			if aws.ToString(a.Name) == "email" {
				return aws.ToString(a.Value)
			}
		}
		return ""
	}
	if got := email(); got != oldEmail {
		t.Fatalf("email before verification = %q", got)
	}
	_, err := e.idp.VerifyUserAttribute(e.ctx, &cidp.VerifyUserAttributeInput{AccessToken: token, AttributeName: aws.String("email"), Code: aws.String(e.lastCode(t, newEmail))})
	ok(t, err)
	if got := email(); got != newEmail {
		t.Fatalf("email after verification = %q", got)
	}
}

func deviceVerifier(t *testing.T, group, key string) string {
	t.Helper()
	modulus, ok := new(big.Int).SetString(deviceSRPModulus, 16)
	if !ok {
		t.Fatal("invalid device SRP test modulus")
	}
	inner := sha256.Sum256([]byte(group + key + ":" + devicePassword))
	// Cognito hashes the decoded hex, so salt and the inner hash are concatenated as bytes.
	x := sha256.Sum256(append([]byte{1, 2, 3}, inner[:]...))
	v := new(big.Int).Exp(big.NewInt(2), new(big.Int).SetBytes(x[:]), modulus)
	return base64.StdEncoding.EncodeToString(v.Bytes())
}

const deviceSRPModulus = "FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74" +
	"020BBEA63B139B22514A08798E3404DDEF9519B3CD3A431B302B0A6DF25F1437" +
	"4FE1356D6D51C245E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED" +
	"EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE45B3DC2007CB8A163BF05" +
	"98DA48361C55D39A69163FA8FD24CF5F83655D23DCA3AD961C62F356208552BB" +
	"9ED529077096966D670C354E4ABC9804F1746C08CA18217C32905E462E36CE3B" +
	"E39E772C180E86039B2783A2EC07A28FB5C55DF06F4C52C9DE2BCBF695581718" +
	"3995497CEA956AE515D2261898FA051015728E5A8AAAC42DAD33170D04507A33" +
	"A85521ABDF1CBA64ECFB850458DBEF0A8AEA71575D060C7DB3970F85A6E1E4C7" +
	"ABF5AE8CDB0933D71E8C94E04A25619DCEE3D2261AD2EE6BF12FFA06D98A0864" +
	"D87602733EC86A64521F2B18177B200CBBE117577A615D6C770988C0BAD946E2" +
	"08E24FA074E5AB3143DB5BFCE0FD108E4B82D120A93AD2CAFFFFFFFFFFFFFFFF"
