package kms_test

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awskms "github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/smithy-go"

	"github.com/6cclab/stackyard/pkg/aws/awstest"
	"github.com/6cclab/stackyard/pkg/aws/kms"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func start(t *testing.T) (*kms.Service, *awskms.Client, *awstest.Clock) {
	t.Helper()
	st := awstest.New(t)
	clock := awstest.NewClock()
	svc, err := kms.Open(st.StateDir, nil, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	st.Edge.Handle("kms", svc.Handler(), kms.TargetPrefix)
	return svc, awskms.NewFromConfig(st.Config()), clock
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func newKey(t *testing.T, c *awskms.Client, in *awskms.CreateKeyInput) *types.KeyMetadata {
	t.Helper()
	out, err := c.CreateKey(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return out.KeyMetadata
}

func TestKeyLifecycleAndReferences(t *testing.T) {
	svc, c, clock := start(t)
	ctx := context.Background()
	k := newKey(t, c, &awskms.CreateKeyInput{Description: aws.String("app key"), Tags: []types.Tag{{TagKey: aws.String("env"), TagValue: aws.String("dev")}}})
	if !strings.HasPrefix(aws.ToString(k.Arn), "arn:aws:kms:us-east-1:000000000000:key/") || k.KeySpec != types.KeySpecSymmetricDefault || k.KeyState != types.KeyStateEnabled {
		t.Errorf("key = %+v", k)
	}

	if _, err := c.CreateAlias(ctx, &awskms.CreateAliasInput{AliasName: aws.String("alias/app"), TargetKeyId: k.KeyId}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateAlias(ctx, &awskms.CreateAliasInput{AliasName: aws.String("alias/app"), TargetKeyId: k.KeyId}); code(err) != "AlreadyExistsException" {
		t.Errorf("duplicate alias: %v", err)
	}
	if _, err := c.CreateAlias(ctx, &awskms.CreateAliasInput{AliasName: aws.String("alias/aws/x"), TargetKeyId: k.KeyId}); err == nil {
		t.Error("alias/aws/ prefix accepted")
	}
	for _, ref := range []string{aws.ToString(k.KeyId), aws.ToString(k.Arn), "alias/app", "arn:aws:kms:us-east-1:000000000000:alias/app"} {
		d, err := c.DescribeKey(ctx, &awskms.DescribeKeyInput{KeyId: aws.String(ref)})
		if err != nil || aws.ToString(d.KeyMetadata.KeyId) != aws.ToString(k.KeyId) {
			t.Errorf("DescribeKey(%s) = %v, %v", ref, d, err)
		}
	}
	if _, err := c.DescribeKey(ctx, &awskms.DescribeKeyInput{KeyId: aws.String("alias/nope")}); code(err) != "NotFoundException" {
		t.Errorf("missing alias: %v", err)
	}
	if _, err := c.DescribeKey(ctx, &awskms.DescribeKeyInput{KeyId: aws.String("1234abcd-12ab-34cd-56ef-1234567890ab")}); code(err) != "NotFoundException" {
		t.Errorf("missing key: %v", err)
	}
	al, err := c.ListAliases(ctx, &awskms.ListAliasesInput{KeyId: k.KeyId})
	if err != nil || len(al.Aliases) != 1 || aws.ToString(al.Aliases[0].TargetKeyId) != aws.ToString(k.KeyId) {
		t.Fatalf("aliases = %+v, %v", al, err)
	}

	k2 := newKey(t, c, &awskms.CreateKeyInput{})
	if _, err := c.UpdateAlias(ctx, &awskms.UpdateAliasInput{AliasName: aws.String("alias/app"), TargetKeyId: k2.KeyId}); err != nil {
		t.Fatal(err)
	}
	d, _ := c.DescribeKey(ctx, &awskms.DescribeKeyInput{KeyId: aws.String("alias/app")})
	if aws.ToString(d.KeyMetadata.KeyId) != aws.ToString(k2.KeyId) {
		t.Errorf("alias still points at the old key")
	}

	// Disabled keys refuse to encrypt; describing still works.
	if _, err := c.DisableKey(ctx, &awskms.DisableKeyInput{KeyId: k.KeyId}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Encrypt(ctx, &awskms.EncryptInput{KeyId: k.KeyId, Plaintext: []byte("x")}); code(err) != "DisabledException" {
		t.Errorf("encrypt with disabled key: %v", err)
	}
	if _, err := c.EnableKey(ctx, &awskms.EnableKeyInput{KeyId: k.KeyId}); err != nil {
		t.Fatal(err)
	}

	// Scheduled deletion: PendingDeletion at once, gone when the clock
	// passes the window and the service ticks.
	if _, err := c.ScheduleKeyDeletion(ctx, &awskms.ScheduleKeyDeletionInput{KeyId: k.KeyId, PendingWindowInDays: aws.Int32(3)}); code(err) != "ValidationException" {
		t.Errorf("3-day window: %v", err)
	}
	sd, err := c.ScheduleKeyDeletion(ctx, &awskms.ScheduleKeyDeletionInput{KeyId: k.KeyId, PendingWindowInDays: aws.Int32(7)})
	if err != nil {
		t.Fatal(err)
	}
	if want := clock.Now().AddDate(0, 0, 7); !sd.DeletionDate.Equal(want) || sd.KeyState != types.KeyStatePendingDeletion {
		t.Errorf("schedule = %v %v, want %v", sd.DeletionDate, sd.KeyState, want)
	}
	if _, err := c.Encrypt(ctx, &awskms.EncryptInput{KeyId: k.KeyId, Plaintext: []byte("x")}); code(err) != "KMSInvalidStateException" {
		t.Errorf("encrypt while pending deletion: %v", err)
	}
	if _, err := c.EnableKey(ctx, &awskms.EnableKeyInput{KeyId: k.KeyId}); code(err) != "KMSInvalidStateException" {
		t.Errorf("enable while pending deletion: %v", err)
	}
	clock.Advance(7*24*time.Hour - time.Second)
	svc.Tick(ctx)
	if _, err := c.DescribeKey(ctx, &awskms.DescribeKeyInput{KeyId: k.KeyId}); err != nil {
		t.Errorf("key purged a second early: %v", err)
	}
	clock.Advance(time.Second)
	svc.Tick(ctx)
	if _, err := c.DescribeKey(ctx, &awskms.DescribeKeyInput{KeyId: k.KeyId}); code(err) != "NotFoundException" {
		t.Errorf("key after its window: %v", err)
	}

	// Cancelling brings the key back disabled.
	if _, err := c.ScheduleKeyDeletion(ctx, &awskms.ScheduleKeyDeletionInput{KeyId: k2.KeyId}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CancelKeyDeletion(ctx, &awskms.CancelKeyDeletionInput{KeyId: k2.KeyId}); err != nil {
		t.Fatal(err)
	}
	d, _ = c.DescribeKey(ctx, &awskms.DescribeKeyInput{KeyId: k2.KeyId})
	if d.KeyMetadata.KeyState != types.KeyStateDisabled || d.KeyMetadata.DeletionDate != nil {
		t.Errorf("cancelled key = %+v", d.KeyMetadata)
	}
}

func TestCreateKeyRejectsBadSpecs(t *testing.T) {
	_, c, _ := start(t)
	ctx := context.Background()
	if _, err := c.CreateKey(ctx, &awskms.CreateKeyInput{KeySpec: types.KeySpecRsa2048}); code(err) != "ValidationException" {
		t.Errorf("RSA without usage: %v", err)
	}
	if _, err := c.CreateKey(ctx, &awskms.CreateKeyInput{KeySpec: types.KeySpecHmac256, KeyUsage: types.KeyUsageTypeEncryptDecrypt}); code(err) != "UnsupportedOperationException" {
		t.Errorf("HMAC for encryption: %v", err)
	}
	if _, err := c.CreateKey(ctx, &awskms.CreateKeyInput{Policy: aws.String("not json")}); code(err) != "MalformedPolicyDocumentException" {
		t.Errorf("bad policy: %v", err)
	}
}

func TestEncryptDecryptBindsContextAndNamesItsKey(t *testing.T) {
	_, c, _ := start(t)
	ctx := context.Background()
	k := newKey(t, c, &awskms.CreateKeyInput{})
	other := newKey(t, c, &awskms.CreateKeyInput{})
	ec := map[string]string{"app": "billing", "env": "dev"}
	enc, err := c.Encrypt(ctx, &awskms.EncryptInput{KeyId: k.KeyId, Plaintext: []byte("hello"), EncryptionContext: ec})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(enc.KeyId) != aws.ToString(k.Arn) {
		t.Errorf("encrypt KeyId = %s", aws.ToString(enc.KeyId))
	}
	dec, err := c.Decrypt(ctx, &awskms.DecryptInput{CiphertextBlob: enc.CiphertextBlob, EncryptionContext: ec})
	if err != nil || string(dec.Plaintext) != "hello" || aws.ToString(dec.KeyId) != aws.ToString(k.Arn) {
		t.Fatalf("decrypt without KeyId = %+v, %v", dec, err)
	}
	if _, err := c.Decrypt(ctx, &awskms.DecryptInput{CiphertextBlob: enc.CiphertextBlob, EncryptionContext: map[string]string{"app": "other"}}); code(err) != "InvalidCiphertextException" {
		t.Errorf("wrong context: %v", err)
	}
	if _, err := c.Decrypt(ctx, &awskms.DecryptInput{CiphertextBlob: enc.CiphertextBlob}); code(err) != "InvalidCiphertextException" {
		t.Errorf("missing context: %v", err)
	}
	tampered := append([]byte(nil), enc.CiphertextBlob...)
	tampered[len(tampered)-1] ^= 1
	if _, err := c.Decrypt(ctx, &awskms.DecryptInput{CiphertextBlob: tampered, EncryptionContext: ec}); code(err) != "InvalidCiphertextException" {
		t.Errorf("tampered blob: %v", err)
	}
	if _, err := c.Decrypt(ctx, &awskms.DecryptInput{CiphertextBlob: enc.CiphertextBlob, EncryptionContext: ec, KeyId: other.KeyId}); code(err) != "IncorrectKeyException" {
		t.Errorf("wrong KeyId: %v", err)
	}

	re, err := c.ReEncrypt(ctx, &awskms.ReEncryptInput{CiphertextBlob: enc.CiphertextBlob, SourceEncryptionContext: ec, DestinationKeyId: other.KeyId})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(re.KeyId) != aws.ToString(other.Arn) || aws.ToString(re.SourceKeyId) != aws.ToString(k.Arn) {
		t.Errorf("reencrypt = %+v", re)
	}
	dec, err = c.Decrypt(ctx, &awskms.DecryptInput{CiphertextBlob: re.CiphertextBlob})
	if err != nil || string(dec.Plaintext) != "hello" {
		t.Errorf("decrypt after reencrypt = %+v, %v", dec, err)
	}

	// A disabled key can't decrypt what it made.
	c.DisableKey(ctx, &awskms.DisableKeyInput{KeyId: k.KeyId})
	if _, err := c.Decrypt(ctx, &awskms.DecryptInput{CiphertextBlob: enc.CiphertextBlob, EncryptionContext: ec}); code(err) != "DisabledException" {
		t.Errorf("decrypt with disabled key: %v", err)
	}
}

func TestGenerateDataKeysAndRandom(t *testing.T) {
	_, c, _ := start(t)
	ctx := context.Background()
	k := newKey(t, c, &awskms.CreateKeyInput{})
	dk, err := c.GenerateDataKey(ctx, &awskms.GenerateDataKeyInput{KeyId: k.KeyId, KeySpec: types.DataKeySpecAes256})
	if err != nil || len(dk.Plaintext) != 32 {
		t.Fatalf("data key = %+v, %v", dk, err)
	}
	dec, err := c.Decrypt(ctx, &awskms.DecryptInput{CiphertextBlob: dk.CiphertextBlob})
	if err != nil || string(dec.Plaintext) != string(dk.Plaintext) {
		t.Errorf("the data key's blob doesn't decrypt to its plaintext: %v", err)
	}
	if _, err := c.GenerateDataKey(ctx, &awskms.GenerateDataKeyInput{KeyId: k.KeyId, KeySpec: types.DataKeySpecAes128, NumberOfBytes: aws.Int32(5)}); code(err) != "ValidationException" {
		t.Errorf("both KeySpec and NumberOfBytes: %v", err)
	}
	wp, err := c.GenerateDataKeyWithoutPlaintext(ctx, &awskms.GenerateDataKeyWithoutPlaintextInput{KeyId: k.KeyId, NumberOfBytes: aws.Int32(20)})
	if err != nil || len(wp.CiphertextBlob) == 0 {
		t.Errorf("without plaintext = %+v, %v", wp, err)
	}
	pair, err := c.GenerateDataKeyPair(ctx, &awskms.GenerateDataKeyPairInput{KeyId: k.KeyId, KeyPairSpec: types.DataKeyPairSpecEccNistP256})
	if err != nil {
		t.Fatal(err)
	}
	priv, err := x509.ParsePKCS8PrivateKey(pair.PrivateKeyPlaintext)
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := x509.ParsePKIXPublicKey(pair.PublicKey)
	if !priv.(*ecdsa.PrivateKey).PublicKey.Equal(pub) {
		t.Error("public key doesn't match the private key")
	}
	dec, _ = c.Decrypt(ctx, &awskms.DecryptInput{CiphertextBlob: pair.PrivateKeyCiphertextBlob})
	if string(dec.Plaintext) != string(pair.PrivateKeyPlaintext) {
		t.Error("private key blob doesn't decrypt to the private key")
	}
	rnd, err := c.GenerateRandom(ctx, &awskms.GenerateRandomInput{NumberOfBytes: aws.Int32(64)})
	if err != nil || len(rnd.Plaintext) != 64 {
		t.Errorf("random = %v", err)
	}
}

func TestSignVerify(t *testing.T) {
	_, c, _ := start(t)
	ctx := context.Background()
	msg := []byte("release v1.2.3")
	digest := sha256.Sum256(msg)
	cases := []struct {
		spec types.KeySpec
		alg  types.SigningAlgorithmSpec
	}{
		{types.KeySpecRsa2048, types.SigningAlgorithmSpecRsassaPssSha256},
		{types.KeySpecRsa2048, types.SigningAlgorithmSpecRsassaPkcs1V15Sha256},
		{types.KeySpecEccNistP256, types.SigningAlgorithmSpecEcdsaSha256},
		{types.KeySpecEccNistP384, types.SigningAlgorithmSpecEcdsaSha384},
	}
	for _, tc := range cases {
		k := newKey(t, c, &awskms.CreateKeyInput{KeySpec: tc.spec, KeyUsage: types.KeyUsageTypeSignVerify})
		sig, err := c.Sign(ctx, &awskms.SignInput{KeyId: k.KeyId, Message: msg, SigningAlgorithm: tc.alg})
		if err != nil {
			t.Fatalf("%s %s: %v", tc.spec, tc.alg, err)
		}
		v, err := c.Verify(ctx, &awskms.VerifyInput{KeyId: k.KeyId, Message: msg, Signature: sig.Signature, SigningAlgorithm: tc.alg})
		if err != nil || !v.SignatureValid {
			t.Errorf("%s %s verify = %v, %v", tc.spec, tc.alg, v, err)
		}
		if _, err := c.Verify(ctx, &awskms.VerifyInput{KeyId: k.KeyId, Message: []byte("tampered"), Signature: sig.Signature, SigningAlgorithm: tc.alg}); code(err) != "KMSInvalidSignatureException" {
			t.Errorf("%s %s verify of another message: %v", tc.spec, tc.alg, err)
		}
	}

	// A signature verifies against the public key outside KMS, and a
	// DIGEST message gives the same result as RAW.
	k := newKey(t, c, &awskms.CreateKeyInput{KeySpec: types.KeySpecRsa2048, KeyUsage: types.KeyUsageTypeSignVerify})
	sig, err := c.Sign(ctx, &awskms.SignInput{KeyId: k.KeyId, Message: digest[:], MessageType: types.MessageTypeDigest, SigningAlgorithm: types.SigningAlgorithmSpecRsassaPkcs1V15Sha256})
	if err != nil {
		t.Fatal(err)
	}
	pk, err := c.GetPublicKey(ctx, &awskms.GetPublicKeyInput{KeyId: k.KeyId})
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.ParsePKIXPublicKey(pk.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if rsa.VerifyPKCS1v15(pub.(*rsa.PublicKey), crypto.SHA256, digest[:], sig.Signature) != nil {
		t.Error("signature doesn't verify with the public key")
	}
	v, err := c.Verify(ctx, &awskms.VerifyInput{KeyId: k.KeyId, Message: msg, Signature: sig.Signature, SigningAlgorithm: types.SigningAlgorithmSpecRsassaPkcs1V15Sha256})
	if err != nil || !v.SignatureValid {
		t.Errorf("RAW verify of a DIGEST signature = %v, %v", v, err)
	}

	ecc := newKey(t, c, &awskms.CreateKeyInput{KeySpec: types.KeySpecEccNistP256, KeyUsage: types.KeyUsageTypeSignVerify})
	if _, err := c.Sign(ctx, &awskms.SignInput{KeyId: ecc.KeyId, Message: msg, SigningAlgorithm: types.SigningAlgorithmSpecEcdsaSha384}); code(err) != "InvalidKeyUsageException" {
		t.Errorf("P-256 key with SHA-384: %v", err)
	}
	sym := newKey(t, c, &awskms.CreateKeyInput{})
	if _, err := c.Sign(ctx, &awskms.SignInput{KeyId: sym.KeyId, Message: msg, SigningAlgorithm: types.SigningAlgorithmSpecEcdsaSha256}); code(err) != "InvalidKeyUsageException" {
		t.Errorf("symmetric key signing: %v", err)
	}
	if _, err := c.GetPublicKey(ctx, &awskms.GetPublicKeyInput{KeyId: sym.KeyId}); code(err) != "UnsupportedOperationException" {
		t.Errorf("public key of a symmetric key: %v", err)
	}
}

func TestRSAEncryptDecrypt(t *testing.T) {
	_, c, _ := start(t)
	ctx := context.Background()
	k := newKey(t, c, &awskms.CreateKeyInput{KeySpec: types.KeySpecRsa2048, KeyUsage: types.KeyUsageTypeEncryptDecrypt})
	enc, err := c.Encrypt(ctx, &awskms.EncryptInput{KeyId: k.KeyId, Plaintext: []byte("small"), EncryptionAlgorithm: types.EncryptionAlgorithmSpecRsaesOaepSha256})
	if err != nil {
		t.Fatal(err)
	}
	dec, err := c.Decrypt(ctx, &awskms.DecryptInput{KeyId: k.KeyId, CiphertextBlob: enc.CiphertextBlob, EncryptionAlgorithm: types.EncryptionAlgorithmSpecRsaesOaepSha256})
	if err != nil || string(dec.Plaintext) != "small" {
		t.Errorf("decrypt = %+v, %v", dec, err)
	}
	if _, err := c.Encrypt(ctx, &awskms.EncryptInput{KeyId: k.KeyId, Plaintext: []byte("x")}); code(err) != "InvalidKeyUsageException" {
		t.Errorf("RSA encrypt without an algorithm: %v", err)
	}
}

func TestGenerateAndVerifyMac(t *testing.T) {
	_, c, _ := start(t)
	ctx := context.Background()
	k := newKey(t, c, &awskms.CreateKeyInput{KeySpec: types.KeySpecHmac256, KeyUsage: types.KeyUsageTypeGenerateVerifyMac})
	m, err := c.GenerateMac(ctx, &awskms.GenerateMacInput{KeyId: k.KeyId, Message: []byte("m"), MacAlgorithm: types.MacAlgorithmSpecHmacSha256})
	if err != nil || len(m.Mac) != 32 {
		t.Fatalf("mac = %v, %v", m, err)
	}
	v, err := c.VerifyMac(ctx, &awskms.VerifyMacInput{KeyId: k.KeyId, Message: []byte("m"), Mac: m.Mac, MacAlgorithm: types.MacAlgorithmSpecHmacSha256})
	if err != nil || !v.MacValid {
		t.Errorf("verify = %v, %v", v, err)
	}
	if _, err := c.VerifyMac(ctx, &awskms.VerifyMacInput{KeyId: k.KeyId, Message: []byte("other"), Mac: m.Mac, MacAlgorithm: types.MacAlgorithmSpecHmacSha256}); code(err) != "KMSInvalidMacException" {
		t.Errorf("verify of another message: %v", err)
	}
	if _, err := c.GenerateMac(ctx, &awskms.GenerateMacInput{KeyId: k.KeyId, Message: []byte("m"), MacAlgorithm: types.MacAlgorithmSpecHmacSha512}); code(err) != "InvalidKeyUsageException" {
		t.Errorf("wrong MAC algorithm: %v", err)
	}
}

func TestPolicyRotationTagsAndGrants(t *testing.T) {
	_, c, _ := start(t)
	ctx := context.Background()
	k := newKey(t, c, &awskms.CreateKeyInput{})

	p, err := c.GetKeyPolicy(ctx, &awskms.GetKeyPolicyInput{KeyId: k.KeyId, PolicyName: aws.String("default")})
	if err != nil || !strings.Contains(aws.ToString(p.Policy), `"Sid":"Enable IAM User Permissions"`) || !strings.Contains(aws.ToString(p.Policy), "arn:aws:iam::000000000000:root") {
		t.Fatalf("default policy = %v, %v", p, err)
	}
	custom := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"kms:Decrypt","Resource":"*"}]}`
	if _, err := c.PutKeyPolicy(ctx, &awskms.PutKeyPolicyInput{KeyId: k.KeyId, PolicyName: aws.String("default"), Policy: aws.String(custom)}); err != nil {
		t.Fatal(err)
	}
	p, _ = c.GetKeyPolicy(ctx, &awskms.GetKeyPolicyInput{KeyId: k.KeyId})
	if aws.ToString(p.Policy) != custom {
		t.Errorf("policy = %s", aws.ToString(p.Policy))
	}
	if _, err := c.GetKeyPolicy(ctx, &awskms.GetKeyPolicyInput{KeyId: k.KeyId, PolicyName: aws.String("other")}); code(err) != "NotFoundException" {
		t.Errorf("policy other: %v", err)
	}
	lp, _ := c.ListKeyPolicies(ctx, &awskms.ListKeyPoliciesInput{KeyId: k.KeyId})
	if len(lp.PolicyNames) != 1 || lp.PolicyNames[0] != "default" {
		t.Errorf("policy names = %v", lp.PolicyNames)
	}

	rs, _ := c.GetKeyRotationStatus(ctx, &awskms.GetKeyRotationStatusInput{KeyId: k.KeyId})
	if rs.KeyRotationEnabled {
		t.Error("rotation on by default")
	}
	if _, err := c.EnableKeyRotation(ctx, &awskms.EnableKeyRotationInput{KeyId: k.KeyId, RotationPeriodInDays: aws.Int32(30)}); code(err) != "ValidationException" {
		t.Errorf("30-day rotation: %v", err)
	}
	if _, err := c.EnableKeyRotation(ctx, &awskms.EnableKeyRotationInput{KeyId: k.KeyId, RotationPeriodInDays: aws.Int32(180)}); err != nil {
		t.Fatal(err)
	}
	rs, _ = c.GetKeyRotationStatus(ctx, &awskms.GetKeyRotationStatusInput{KeyId: k.KeyId})
	if !rs.KeyRotationEnabled || aws.ToInt32(rs.RotationPeriodInDays) != 180 || rs.NextRotationDate == nil {
		t.Errorf("rotation = %+v", rs)
	}
	c.DisableKeyRotation(ctx, &awskms.DisableKeyRotationInput{KeyId: k.KeyId})
	rs, _ = c.GetKeyRotationStatus(ctx, &awskms.GetKeyRotationStatusInput{KeyId: k.KeyId})
	if rs.KeyRotationEnabled {
		t.Error("rotation still on")
	}
	asym := newKey(t, c, &awskms.CreateKeyInput{KeySpec: types.KeySpecEccNistP256, KeyUsage: types.KeyUsageTypeSignVerify})
	if _, err := c.EnableKeyRotation(ctx, &awskms.EnableKeyRotationInput{KeyId: asym.KeyId}); code(err) != "UnsupportedOperationException" {
		t.Errorf("rotating an asymmetric key: %v", err)
	}

	c.TagResource(ctx, &awskms.TagResourceInput{KeyId: k.KeyId, Tags: []types.Tag{{TagKey: aws.String("a"), TagValue: aws.String("1")}, {TagKey: aws.String("b"), TagValue: aws.String("2")}}})
	c.TagResource(ctx, &awskms.TagResourceInput{KeyId: k.KeyId, Tags: []types.Tag{{TagKey: aws.String("a"), TagValue: aws.String("3")}}})
	c.UntagResource(ctx, &awskms.UntagResourceInput{KeyId: k.KeyId, TagKeys: []string{"b"}})
	tags, _ := c.ListResourceTags(ctx, &awskms.ListResourceTagsInput{KeyId: k.KeyId})
	if len(tags.Tags) != 1 || aws.ToString(tags.Tags[0].TagValue) != "3" {
		t.Errorf("tags = %+v", tags.Tags)
	}

	g, err := c.CreateGrant(ctx, &awskms.CreateGrantInput{KeyId: k.KeyId, GranteePrincipal: aws.String("arn:aws:iam::000000000000:role/app"),
		Operations: []types.GrantOperation{types.GrantOperationDecrypt}, Name: aws.String("g1")})
	if err != nil {
		t.Fatal(err)
	}
	again, _ := c.CreateGrant(ctx, &awskms.CreateGrantInput{KeyId: k.KeyId, GranteePrincipal: aws.String("arn:aws:iam::000000000000:role/app"),
		Operations: []types.GrantOperation{types.GrantOperationDecrypt}, Name: aws.String("g1")})
	if aws.ToString(again.GrantId) != aws.ToString(g.GrantId) {
		t.Error("a named grant isn't idempotent")
	}
	lg, _ := c.ListGrants(ctx, &awskms.ListGrantsInput{KeyId: k.KeyId})
	if len(lg.Grants) != 1 || aws.ToString(lg.Grants[0].GrantId) != aws.ToString(g.GrantId) {
		t.Fatalf("grants = %+v", lg.Grants)
	}
	if _, err := c.RetireGrant(ctx, &awskms.RetireGrantInput{GrantToken: g.GrantToken}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RevokeGrant(ctx, &awskms.RevokeGrantInput{KeyId: k.KeyId, GrantId: g.GrantId}); code(err) != "InvalidGrantIdException" {
		t.Errorf("revoke of a retired grant: %v", err)
	}
}

func TestListKeysPagesAndRegionsAreSeparate(t *testing.T) {
	_, c, _ := start(t)
	ctx := context.Background()
	for range 3 {
		newKey(t, c, &awskms.CreateKeyInput{})
	}
	var n, pages int
	var marker *string
	for {
		out, err := c.ListKeys(ctx, &awskms.ListKeysInput{Limit: aws.Int32(2), Marker: marker})
		if err != nil {
			t.Fatal(err)
		}
		n += len(out.Keys)
		pages++
		if !out.Truncated {
			break
		}
		marker = out.NextMarker
	}
	if n != 3 || pages != 2 {
		t.Errorf("listed %d keys in %d pages, want 3 in 2", n, pages)
	}
}

func TestServiceAPIForOtherServices(t *testing.T) {
	svc, c, _ := start(t)
	ctx := context.Background()
	k := newKey(t, c, &awskms.CreateKeyInput{})
	c.CreateAlias(ctx, &awskms.CreateAliasInput{AliasName: aws.String("alias/s"), TargetKeyId: k.KeyId})
	blob, err := svc.EncryptFor(ctx, "000000000000", "us-east-1", "alias/s", []byte("secret value"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := svc.DecryptFor(ctx, "000000000000", "us-east-1", aws.ToString(k.KeyId), blob)
	if err != nil || string(plain) != "secret value" {
		t.Errorf("DecryptFor = %q, %v", plain, err)
	}
	if err := svc.CheckKey(ctx, "000000000000", "us-east-1", "alias/missing"); code(err) != "NotFoundException" {
		t.Errorf("CheckKey of a missing alias: %v", err)
	}
	if err := svc.CheckKey(ctx, "000000000000", "eu-west-1", aws.ToString(k.KeyId)); code(err) != "NotFoundException" {
		t.Errorf("CheckKey in another region: %v", err)
	}
}
