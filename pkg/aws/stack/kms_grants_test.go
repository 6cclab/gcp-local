package stack_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	kms "github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
)

// kmsGrantFixture is a key and a user with no IAM permissions, and a
// ciphertext for each of two encryption contexts.
type kmsGrantFixture struct {
	e       iamTest
	root    *kms.Client
	user    *kms.Client
	userARN string
	key     *string
	blobA   []byte // encrypted with {"app": "a"}
	blobB   []byte // encrypted with {"app": "b"}
}

func newKMSGrantFixture(t *testing.T) kmsGrantFixture {
	t.Helper()
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	arn, user := e.user(t, "")
	root := e.kms(e.edge.Config())
	key := mustOK[*kms.CreateKeyOutput](t)(root.CreateKey(ctx, &kms.CreateKeyInput{})).KeyMetadata.KeyId
	seal := func(app string) []byte {
		return mustOK[*kms.EncryptOutput](t)(root.Encrypt(ctx, &kms.EncryptInput{KeyId: key, Plaintext: []byte("payload"),
			EncryptionContext: map[string]string{"app": app}})).CiphertextBlob
	}
	return kmsGrantFixture{e: e, root: root, user: e.kms(user), userARN: arn, key: key, blobA: seal("a"), blobB: seal("b")}
}

func (f kmsGrantFixture) decrypt(t *testing.T, blob []byte, app string) error {
	t.Helper()
	_, err := f.user.Decrypt(t.Context(), &kms.DecryptInput{CiphertextBlob: blob, KeyId: f.key,
		EncryptionContext: map[string]string{"app": app}})
	return err
}

func TestKMSGrantLetsAGranteeWithNoIAMPermissionDecrypt(t *testing.T) {
	f := newKMSGrantFixture(t)
	ctx := t.Context()
	if err := f.decrypt(t, f.blobA, "a"); err == nil {
		t.Fatal("a user with no permissions decrypted before any grant")
	}
	grant := mustOK[*kms.CreateGrantOutput](t)(f.root.CreateGrant(ctx, &kms.CreateGrantInput{KeyId: f.key, GranteePrincipal: &f.userARN,
		Operations: []kmstypes.GrantOperation{kmstypes.GrantOperationDecrypt}}))
	if err := f.decrypt(t, f.blobA, "a"); err != nil {
		t.Fatalf("decrypt through the grant: %v", err)
	}
	// The grant lists Decrypt only.
	_, err := f.user.Encrypt(ctx, &kms.EncryptInput{KeyId: f.key, Plaintext: []byte("x")})
	wantAPI(t, err, "AccessDeniedException", "")
	// A grant token makes the grant effective at once; one that aws-local didn't issue is refused.
	_, err = f.user.Decrypt(ctx, &kms.DecryptInput{CiphertextBlob: f.blobA, KeyId: f.key,
		EncryptionContext: map[string]string{"app": "a"}, GrantTokens: []string{aws.ToString(grant.GrantToken)}})
	if err != nil {
		t.Errorf("decrypt with the grant's token: %v", err)
	}
	_, err = f.user.Decrypt(ctx, &kms.DecryptInput{CiphertextBlob: f.blobA, KeyId: f.key,
		EncryptionContext: map[string]string{"app": "a"}, GrantTokens: []string{"not-a-token"}})
	wantAPI(t, err, "InvalidGrantTokenException", "")
}

func TestKMSGrantConstraintRefusesAnotherContext(t *testing.T) {
	f := newKMSGrantFixture(t)
	mustOK[*kms.CreateGrantOutput](t)(f.root.CreateGrant(t.Context(), &kms.CreateGrantInput{KeyId: f.key, GranteePrincipal: &f.userARN,
		Operations:  []kmstypes.GrantOperation{kmstypes.GrantOperationDecrypt},
		Constraints: &kmstypes.GrantConstraints{EncryptionContextEquals: map[string]string{"app": "a"}}}))
	if err := f.decrypt(t, f.blobA, "a"); err != nil {
		t.Fatalf("decrypt with the constrained context: %v", err)
	}
	wantAPI(t, f.decrypt(t, f.blobB, "b"), "AccessDeniedException", "")
}

func TestKMSRetiredGrantStopsWorking(t *testing.T) {
	f := newKMSGrantFixture(t)
	ctx := t.Context()
	grant := mustOK[*kms.CreateGrantOutput](t)(f.root.CreateGrant(ctx, &kms.CreateGrantInput{KeyId: f.key, GranteePrincipal: &f.userARN,
		Operations: []kmstypes.GrantOperation{kmstypes.GrantOperationDecrypt}}))
	if err := f.decrypt(t, f.blobA, "a"); err != nil {
		t.Fatal(err)
	}
	mustOK[*kms.RetireGrantOutput](t)(f.root.RetireGrant(ctx, &kms.RetireGrantInput{GrantToken: grant.GrantToken}))
	wantAPI(t, f.decrypt(t, f.blobA, "a"), "AccessDeniedException", "")

	revoked := mustOK[*kms.CreateGrantOutput](t)(f.root.CreateGrant(ctx, &kms.CreateGrantInput{KeyId: f.key, GranteePrincipal: &f.userARN,
		Operations: []kmstypes.GrantOperation{kmstypes.GrantOperationDecrypt}}))
	mustOK[*kms.RevokeGrantOutput](t)(f.root.RevokeGrant(ctx, &kms.RevokeGrantInput{KeyId: f.key, GrantId: revoked.GrantId}))
	wantAPI(t, f.decrypt(t, f.blobA, "a"), "AccessDeniedException", "")
}

func TestKMSRetiringPrincipalRetiresItsGrant(t *testing.T) {
	f := newKMSGrantFixture(t)
	ctx := t.Context()
	grant := mustOK[*kms.CreateGrantOutput](t)(f.root.CreateGrant(ctx, &kms.CreateGrantInput{KeyId: f.key,
		GranteePrincipal: aws.String("arn:aws:iam::000000000000:user/someone"), RetiringPrincipal: &f.userARN,
		Operations: []kmstypes.GrantOperation{kmstypes.GrantOperationDecrypt}}))
	other := mustOK[*kms.CreateGrantOutput](t)(f.root.CreateGrant(ctx, &kms.CreateGrantInput{KeyId: f.key,
		GranteePrincipal: aws.String("arn:aws:iam::000000000000:user/someone"),
		Operations:       []kmstypes.GrantOperation{kmstypes.GrantOperationDecrypt}}))

	listed := mustOK[*kms.ListRetirableGrantsOutput](t)(f.root.ListRetirableGrants(ctx, &kms.ListRetirableGrantsInput{RetiringPrincipal: &f.userARN}))
	if len(listed.Grants) != 1 || aws.ToString(listed.Grants[0].GrantId) != aws.ToString(grant.GrantId) {
		t.Fatalf("ListRetirableGrants = %+v", listed.Grants)
	}
	// The user has no IAM permission, and is the retiring principal of one grant only.
	_, err := f.user.RetireGrant(ctx, &kms.RetireGrantInput{GrantToken: other.GrantToken})
	wantAPI(t, err, "AccessDeniedException", "")
	mustOK[*kms.RetireGrantOutput](t)(f.user.RetireGrant(ctx, &kms.RetireGrantInput{GrantToken: grant.GrantToken}))
	listed = mustOK[*kms.ListRetirableGrantsOutput](t)(f.root.ListRetirableGrants(ctx, &kms.ListRetirableGrantsInput{RetiringPrincipal: &f.userARN}))
	if len(listed.Grants) != 0 {
		t.Errorf("grants after retiring = %+v", listed.Grants)
	}
}

func TestKMSCreateGrantConditionKeys(t *testing.T) {
	ctx := t.Context()
	e := openIAM(t, "enforce", nil)
	arn, user := e.user(t, `{"Statement":{"Effect":"Allow","Action":"kms:CreateGrant","Resource":"*","Condition":{
		"StringEquals":{"kms:GranteePrincipal":"arn:aws:iam::000000000000:role/worker","kms:GrantConstraintType":"EncryptionContextSubset"},
		"ForAllValues:StringEquals":{"kms:GrantOperations":["Decrypt"]}}}}`)
	root := e.kms(e.edge.Config())
	key := mustOK[*kms.CreateKeyOutput](t)(root.CreateKey(ctx, &kms.CreateKeyInput{})).KeyMetadata.KeyId
	client := e.kms(user)
	create := func(grantee string, ops []kmstypes.GrantOperation, constraints *kmstypes.GrantConstraints) error {
		_, err := client.CreateGrant(ctx, &kms.CreateGrantInput{KeyId: key, GranteePrincipal: &grantee, Operations: ops, Constraints: constraints})
		return err
	}
	decrypt := []kmstypes.GrantOperation{kmstypes.GrantOperationDecrypt}
	subset := &kmstypes.GrantConstraints{EncryptionContextSubset: map[string]string{"app": "a"}}
	const worker = "arn:aws:iam::000000000000:role/worker"
	if err := create(worker, decrypt, subset); err != nil {
		t.Fatalf("grant the policy allows: %v", err)
	}
	wantAPI(t, create(arn, decrypt, subset), "AccessDeniedException", "")
	wantAPI(t, create(worker, []kmstypes.GrantOperation{kmstypes.GrantOperationDecrypt, kmstypes.GrantOperationEncrypt}, subset), "AccessDeniedException", "")
	wantAPI(t, create(worker, decrypt, nil), "AccessDeniedException", "")
}
