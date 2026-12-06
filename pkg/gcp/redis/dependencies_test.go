package redis

import (
	"strings"
	"testing"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"gcp-local/pkg/gcp/gcplocal"
	"gcp-local/pkg/gcp/kms"
)

func TestCMEKRequiresEnabledRegionalKeyAndServiceAgentGrant(t *testing.T) {
	e := newEnv(t)
	keys, err := kms.Open(e.dir, testClock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { keys.Close() })
	e.svc.opts.Keys, e.svc.opts.EnforceIAM = keys, true
	ring, err := keys.CreateKeyRing(e.ctx, &kmspb.CreateKeyRingRequest{Parent: loc, KeyRingId: "redis", KeyRing: &kmspb.KeyRing{}})
	if err != nil {
		t.Fatal(err)
	}
	key, err := keys.CreateCryptoKey(e.ctx, &kmspb.CreateCryptoKeyRequest{
		Parent: ring.Name, CryptoKeyId: "data", CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT},
	})
	if err != nil {
		t.Fatal(err)
	}
	create := func(keyName string) error {
		_, err := e.client.CreateInstance(e.ctx, &redispb.CreateInstanceRequest{Parent: loc, InstanceId: "denied",
			Instance: &redispb.Instance{MemorySizeGb: 1, CustomerManagedKey: keyName}})
		return err
	}
	wantCode(t, create(strings.Replace(key.Name, "europe-west1", "us-central1", 1)), codes.InvalidArgument, "same region")
	wantCode(t, create(ring.Name+"/cryptoKeys/missing"), codes.FailedPrecondition, "key not found")
	wantCode(t, create(key.Name), codes.PermissionDenied, kms.EncrypterRole)

	agent := "serviceAccount:service-" + gcplocal.ProjectNumber("my-project") + "@cloud-redis.iam.gserviceaccount.com"
	if _, err := keys.SetIamPolicy(e.ctx, &iampb.SetIamPolicyRequest{Resource: key.Name, Policy: &iampb.Policy{
		Bindings: []*iampb.Binding{{Role: kms.EncrypterRole, Members: []string{agent}}},
	}}); err != nil {
		t.Fatal(err)
	}
	if got := e.create("cache", &redispb.Instance{MemorySizeGb: 1, CustomerManagedKey: key.Name}); got.CustomerManagedKey != key.Name {
		t.Fatalf("created with CMEK %q, want %q", got.CustomerManagedKey, key.Name)
	}
	if _, err := keys.UpdateCryptoKeyVersion(e.ctx, &kmspb.UpdateCryptoKeyVersionRequest{
		CryptoKeyVersion: &kmspb.CryptoKeyVersion{Name: key.Primary.Name, State: kmspb.CryptoKeyVersion_DISABLED},
		UpdateMask:       &fieldmaskpb.FieldMask{Paths: []string{"state"}},
	}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, create(key.Name), codes.FailedPrecondition, "DISABLED")
}
