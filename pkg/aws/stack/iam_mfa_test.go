package stack_test

import (
	"encoding/base32"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	iam "github.com/aws/aws-sdk-go-v2/service/iam"
	sqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	sts "github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

// A user signs in with a virtual MFA device: the policy's MFA conditions deny
// the user's own keys and allow the session that GetSessionToken issued with a
// code. The clock is stepped, so a code is right for its 30-second step only.
func TestMFASessionAndConditionKeys(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	admin := e.iam(e.edge.Config())
	userARN, userCfg := e.user(t, `{"Statement":[
		{"Effect":"Allow","Action":"sqs:ListQueues","Resource":"*","Condition":{"Bool":{"aws:MultiFactorAuthPresent":"true"}}},
		{"Effect":"Allow","Action":"sqs:CreateQueue","Resource":"*","Condition":{"NumericLessThan":{"aws:MultiFactorAuthAge":"300"}}}]}`)

	device := mustOK[*iam.CreateVirtualMFADeviceOutput](t)(admin.CreateVirtualMFADevice(ctx, &iam.CreateVirtualMFADeviceInput{VirtualMFADeviceName: aws.String("alice-phone")})).VirtualMFADevice
	serial := device.SerialNumber
	if aws.ToString(serial) != "arn:aws:iam::000000000000:mfa/alice-phone" {
		t.Fatalf("serial = %s", aws.ToString(serial))
	}
	seed := mustOK[[]byte](t)(base32.StdEncoding.DecodeString(string(device.Base32StringSeed)))
	code := func(offset time.Duration) *string { return aws.String(awslocal.TOTP(seed, e.clock.Now().Add(offset))) }

	// Two codes that aren't consecutive don't enable the device.
	_, err := admin.EnableMFADevice(ctx, &iam.EnableMFADeviceInput{UserName: aws.String("alice"), SerialNumber: serial,
		AuthenticationCode1: code(0), AuthenticationCode2: code(0)})
	wantAPI(t, err, "InvalidAuthenticationCode", "Authentication code for device is not valid.")
	mustOK[*iam.EnableMFADeviceOutput](t)(admin.EnableMFADevice(ctx, &iam.EnableMFADeviceInput{UserName: aws.String("alice"), SerialNumber: serial,
		AuthenticationCode1: code(-30 * time.Second), AuthenticationCode2: code(0)}))
	listed := mustOK[*iam.ListMFADevicesOutput](t)(admin.ListMFADevices(ctx, &iam.ListMFADevicesInput{UserName: aws.String("alice")}))
	if len(listed.MFADevices) != 1 || aws.ToString(listed.MFADevices[0].SerialNumber) != aws.ToString(serial) || listed.MFADevices[0].EnableDate == nil {
		t.Fatalf("devices = %+v", listed.MFADevices)
	}
	_, err = admin.DeleteUser(ctx, &iam.DeleteUserInput{UserName: aws.String("alice")})
	wantAPI(t, err, "DeleteConflict", "")

	// Without a session that used MFA, the conditions deny.
	queues := e.sqs(userCfg)
	_, err = queues.ListQueues(ctx, &sqs.ListQueuesInput{})
	wantAPI(t, err, "AccessDenied", "")
	tokens := e.sts(userCfg)
	_, err = tokens.GetSessionToken(ctx, &sts.GetSessionTokenInput{SerialNumber: serial, TokenCode: aws.String("000000")})
	wantAPI(t, err, "AccessDenied", "MultiFactorAuthentication failed with invalid MFA one time pass code. ")
	_, err = tokens.GetSessionToken(ctx, &sts.GetSessionTokenInput{SerialNumber: serial})
	wantAPI(t, err, "ValidationError", "")

	// The code of the step that enabled the device is spent; the next step's works once.
	_, err = tokens.GetSessionToken(ctx, &sts.GetSessionTokenInput{SerialNumber: serial, TokenCode: code(0)})
	wantAPI(t, err, "AccessDenied", "MultiFactorAuthentication failed with invalid MFA one time pass code. ")
	e.clock.Advance(30 * time.Second)
	token := code(0)
	issued := mustOK[*sts.GetSessionTokenOutput](t)(tokens.GetSessionToken(ctx, &sts.GetSessionTokenInput{SerialNumber: serial, TokenCode: token})).Credentials
	_, err = tokens.GetSessionToken(ctx, &sts.GetSessionTokenInput{SerialNumber: serial, TokenCode: token})
	wantAPI(t, err, "AccessDenied", "MultiFactorAuthentication failed with invalid MFA one time pass code. ")

	session := e.edge.ConfigAs(aws.ToString(issued.AccessKeyId), aws.ToString(issued.SecretAccessKey), aws.ToString(issued.SessionToken))
	mustOK[*sqs.ListQueuesOutput](t)(e.sqs(session).ListQueues(ctx, &sqs.ListQueuesInput{}))
	mustOK[*sqs.CreateQueueOutput](t)(e.sqs(session).CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("fresh")}))

	// aws:MultiFactorAuthAge grows with the service clock.
	e.clock.Advance(10 * time.Minute)
	_, err = e.sqs(session).CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String("stale")})
	wantAPI(t, err, "AccessDenied", "")
	mustOK[*sqs.ListQueuesOutput](t)(e.sqs(session).ListQueues(ctx, &sqs.ListQueuesInput{}))

	// Another user's code, and a deactivated device, don't count.
	mustOK[*iam.DeactivateMFADeviceOutput](t)(admin.DeactivateMFADevice(ctx, &iam.DeactivateMFADeviceInput{UserName: aws.String("alice"), SerialNumber: serial}))
	e.clock.Advance(30 * time.Second)
	_, err = tokens.GetSessionToken(ctx, &sts.GetSessionTokenInput{SerialNumber: serial, TokenCode: code(0)})
	wantAPI(t, err, "AccessDenied", "MultiFactorAuthentication failed, unable to validate MFA code.  Please verify your MFA serial number is valid and associated with this user.")
	mustOK[*iam.DeleteVirtualMFADeviceOutput](t)(admin.DeleteVirtualMFADevice(ctx, &iam.DeleteVirtualMFADeviceInput{SerialNumber: serial}))
	_ = userARN
}

// A role whose trust policy asks for MFA is assumed with a code, or from a
// session that used one.
func TestAssumeRoleWithMFA(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	admin := e.iam(e.edge.Config())
	userARN, userCfg := e.user(t, `{"Statement":{"Effect":"Allow","Action":"sts:AssumeRole","Resource":"*"}}`)
	trust := `{"Statement":{"Effect":"Allow","Principal":{"AWS":"` + userARN + `"},"Action":"sts:AssumeRole","Condition":{"Bool":{"aws:MultiFactorAuthPresent":"true"}}}}`
	role := mustOK[*iam.CreateRoleOutput](t)(admin.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("guarded"), AssumeRolePolicyDocument: aws.String(trust)})).Role
	device := mustOK[*iam.CreateVirtualMFADeviceOutput](t)(admin.CreateVirtualMFADevice(ctx, &iam.CreateVirtualMFADeviceInput{VirtualMFADeviceName: aws.String("phone")})).VirtualMFADevice
	seed := mustOK[[]byte](t)(base32.StdEncoding.DecodeString(string(device.Base32StringSeed)))
	code := func() *string { return aws.String(awslocal.TOTP(seed, e.clock.Now())) }
	mustOK[*iam.EnableMFADeviceOutput](t)(admin.EnableMFADevice(ctx, &iam.EnableMFADeviceInput{UserName: aws.String("alice"), SerialNumber: device.SerialNumber,
		AuthenticationCode1: aws.String(awslocal.TOTP(seed, e.clock.Now().Add(-30*time.Second))), AuthenticationCode2: code()}))

	tokens := e.sts(userCfg)
	_, err := tokens.AssumeRole(ctx, &sts.AssumeRoleInput{RoleArn: role.Arn, RoleSessionName: aws.String("plain")})
	wantAPI(t, err, "AccessDenied", "")
	e.clock.Advance(30 * time.Second)
	mustOK[*sts.AssumeRoleOutput](t)(tokens.AssumeRole(ctx, &sts.AssumeRoleInput{RoleArn: role.Arn, RoleSessionName: aws.String("with-code"),
		SerialNumber: device.SerialNumber, TokenCode: code()}))

	e.clock.Advance(30 * time.Second)
	issued := mustOK[*sts.GetSessionTokenOutput](t)(tokens.GetSessionToken(ctx, &sts.GetSessionTokenInput{SerialNumber: device.SerialNumber, TokenCode: code()})).Credentials
	session := e.edge.ConfigAs(aws.ToString(issued.AccessKeyId), aws.ToString(issued.SecretAccessKey), aws.ToString(issued.SessionToken))
	mustOK[*sts.AssumeRoleOutput](t)(e.sts(session).AssumeRole(ctx, &sts.AssumeRoleInput{RoleArn: role.Arn, RoleSessionName: aws.String("from-session")}))
}

// A device whose clock has drifted further than a code's window is realigned
// by ResyncMFADevice, with two consecutive codes from the device.
func TestResyncMFADevice(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "log", nil) // codes are checked where policies are
	admin := e.iam(e.edge.Config())
	_, userCfg := e.user(t, "")
	device := mustOK[*iam.CreateVirtualMFADeviceOutput](t)(admin.CreateVirtualMFADevice(ctx, &iam.CreateVirtualMFADeviceInput{VirtualMFADeviceName: aws.String("phone")})).VirtualMFADevice
	seed := mustOK[[]byte](t)(base32.StdEncoding.DecodeString(string(device.Base32StringSeed)))
	at := func(d time.Duration) *string { return aws.String(awslocal.TOTP(seed, e.clock.Now().Add(d))) }
	serial, user := device.SerialNumber, aws.String("alice")
	mustOK[*iam.EnableMFADeviceOutput](t)(admin.EnableMFADevice(ctx, &iam.EnableMFADeviceInput{UserName: user, SerialNumber: serial,
		AuthenticationCode1: at(-30 * time.Second), AuthenticationCode2: at(0)}))

	// The phone is two minutes ahead: its codes are four steps off.
	ahead := 2 * time.Minute
	e.clock.Advance(30 * time.Second)
	tokens := e.sts(userCfg)
	_, err := tokens.GetSessionToken(ctx, &sts.GetSessionTokenInput{SerialNumber: serial, TokenCode: at(ahead)})
	wantAPI(t, err, "AccessDenied", "MultiFactorAuthentication failed with invalid MFA one time pass code. ")
	_, err = admin.ResyncMFADevice(ctx, &iam.ResyncMFADeviceInput{UserName: user, SerialNumber: serial, AuthenticationCode1: at(ahead), AuthenticationCode2: at(ahead)})
	wantAPI(t, err, "InvalidAuthenticationCode", "")
	mustOK[*iam.ResyncMFADeviceOutput](t)(admin.ResyncMFADevice(ctx, &iam.ResyncMFADeviceInput{UserName: user, SerialNumber: serial,
		AuthenticationCode1: at(ahead - 30*time.Second), AuthenticationCode2: at(ahead)}))

	e.clock.Advance(30 * time.Second)
	mustOK[*sts.GetSessionTokenOutput](t)(tokens.GetSessionToken(ctx, &sts.GetSessionTokenInput{SerialNumber: serial, TokenCode: at(ahead)}))
}

// With enforcement off nothing reads MFA conditions, so STS takes any
// six-digit code, as it did before devices were kept.
func TestMFACodesUncheckedWithoutEnforcement(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "off", nil)
	admin := e.iam(e.edge.Config())
	_, userCfg := e.user(t, "")
	device := mustOK[*iam.CreateVirtualMFADeviceOutput](t)(admin.CreateVirtualMFADevice(ctx, &iam.CreateVirtualMFADeviceInput{VirtualMFADeviceName: aws.String("phone")})).VirtualMFADevice
	mustOK[*sts.GetSessionTokenOutput](t)(e.sts(userCfg).GetSessionToken(ctx, &sts.GetSessionTokenInput{SerialNumber: device.SerialNumber, TokenCode: aws.String("123456")}))
}
