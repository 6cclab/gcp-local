package kms

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

const loc = "projects/my-project/locations/europe-west1"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t      *testing.T
	ctx    context.Context
	dir    string
	clock  *clock
	svc    *Service
	srv    *httptest.Server
	client *kms.KeyManagementClient
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, ctx: context.Background(), dir: t.TempDir(), clock: &clock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}}
	e.open()
	t.Cleanup(e.close)
	return e
}

func (e *env) open() {
	svc, err := Open(e.dir, e.clock.now)
	if err != nil {
		e.t.Fatal(err)
	}
	h, err := svc.Handler()
	if err != nil {
		e.t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	c, err := kms.NewKeyManagementClient(e.ctx, option.WithEndpoint(srv.Listener.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		e.t.Fatal(err)
	}
	e.svc, e.srv, e.client = svc, srv, c
}

func (e *env) close() {
	if e.svc == nil {
		return
	}
	e.client.Close()
	e.srv.Close()
	e.svc.Close()
	e.svc = nil
}

func (e *env) ring(id string) string {
	e.t.Helper()
	kr, err := e.client.CreateKeyRing(e.ctx, &kmspb.CreateKeyRingRequest{Parent: loc, KeyRingId: id})
	if err != nil {
		e.t.Fatal(err)
	}
	return kr.Name
}

func (e *env) key(ring, id string, k *kmspb.CryptoKey) *kmspb.CryptoKey {
	e.t.Helper()
	got, err := e.client.CreateCryptoKey(e.ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring, CryptoKeyId: id, CryptoKey: k})
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func code(err error) codes.Code { return status.Code(err) }

func TestEncryptRotateDestroy(t *testing.T) {
	e := newEnv(t)
	ring := e.ring("app")
	k := e.key(ring, "data", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT,
		RotationSchedule:         &kmspb.CryptoKey_RotationPeriod{RotationPeriod: durationpb.New(24 * time.Hour)},
		DestroyScheduledDuration: durationpb.New(24 * time.Hour)})
	if k.Primary.GetName() != k.Name+"/cryptoKeyVersions/1" || !k.NextRotationTime.AsTime().Equal(e.clock.now().Add(24*time.Hour)) {
		t.Fatalf("created: %v", k)
	}
	if _, err := e.client.CreateKeyRing(e.ctx, &kmspb.CreateKeyRingRequest{Parent: loc, KeyRingId: "app"}); code(err) != codes.AlreadyExists {
		t.Errorf("duplicate ring: %v", err)
	}

	enc, err := e.client.Encrypt(e.ctx, &kmspb.EncryptRequest{Name: k.Name, Plaintext: []byte("card 4242"), AdditionalAuthenticatedData: []byte("user-1"),
		PlaintextCrc32C: wrapperspb.Int64(crc([]byte("card 4242")))})
	if err != nil || enc.Name != k.Primary.Name || !enc.VerifiedPlaintextCrc32C || enc.CiphertextCrc32C.GetValue() != crc(enc.Ciphertext) {
		t.Fatalf("encrypt: %v %v", enc, err)
	}
	dec, err := e.client.Decrypt(e.ctx, &kmspb.DecryptRequest{Name: k.Name, Ciphertext: enc.Ciphertext, AdditionalAuthenticatedData: []byte("user-1")})
	if err != nil || string(dec.Plaintext) != "card 4242" || !dec.UsedPrimary {
		t.Fatalf("decrypt: %v %v", dec, err)
	}
	if _, err := e.client.Decrypt(e.ctx, &kmspb.DecryptRequest{Name: k.Name, Ciphertext: enc.Ciphertext, AdditionalAuthenticatedData: []byte("user-2")}); code(err) != codes.InvalidArgument {
		t.Errorf("other additional data: %v", err)
	}
	if _, err := e.client.Encrypt(e.ctx, &kmspb.EncryptRequest{Name: k.Name, Plaintext: []byte("x"), PlaintextCrc32C: wrapperspb.Int64(1)}); code(err) != codes.InvalidArgument {
		t.Errorf("bad checksum: %v", err)
	}
	other := e.key(ring, "other", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT})
	if _, err := e.client.Decrypt(e.ctx, &kmspb.DecryptRequest{Name: other.Name, Ciphertext: enc.Ciphertext, AdditionalAuthenticatedData: []byte("user-1")}); code(err) != codes.InvalidArgument {
		t.Errorf("another key's ciphertext: %v", err)
	}

	// A day later the key has rotated: new data uses version 2, old data
	// still decrypts.
	e.clock.advance(24 * time.Hour)
	got, _ := e.client.GetCryptoKey(e.ctx, &kmspb.GetCryptoKeyRequest{Name: k.Name})
	if got.Primary.GetName() != k.Name+"/cryptoKeyVersions/2" || !got.NextRotationTime.AsTime().Equal(e.clock.now().Add(24*time.Hour)) {
		t.Fatalf("after rotation: %v", got)
	}
	enc2, _ := e.client.Encrypt(e.ctx, &kmspb.EncryptRequest{Name: k.Name, Plaintext: []byte("new")})
	if enc2.Name != got.Primary.Name {
		t.Errorf("encrypted with %s", enc2.Name)
	}
	if dec, err := e.client.Decrypt(e.ctx, &kmspb.DecryptRequest{Name: k.Name, Ciphertext: enc.Ciphertext, AdditionalAuthenticatedData: []byte("user-1")}); err != nil || dec.UsedPrimary {
		t.Errorf("old data after rotation: %v %v", dec, err)
	}

	// Destroying version 1 schedules it; meanwhile it can't decrypt, and it
	// can be restored. After the delay it's gone for good.
	v1 := k.Name + "/cryptoKeyVersions/1"
	d, err := e.client.DestroyCryptoKeyVersion(e.ctx, &kmspb.DestroyCryptoKeyVersionRequest{Name: v1})
	if err != nil || d.State != kmspb.CryptoKeyVersion_DESTROY_SCHEDULED || !d.DestroyTime.AsTime().Equal(e.clock.now().Add(24*time.Hour)) {
		t.Fatalf("destroy: %v %v", d, err)
	}
	if _, err := e.client.Decrypt(e.ctx, &kmspb.DecryptRequest{Name: k.Name, Ciphertext: enc.Ciphertext, AdditionalAuthenticatedData: []byte("user-1")}); code(err) != codes.FailedPrecondition {
		t.Errorf("decrypt with a version scheduled for destruction: %v", err)
	}
	if r, err := e.client.RestoreCryptoKeyVersion(e.ctx, &kmspb.RestoreCryptoKeyVersionRequest{Name: v1}); err != nil || r.State != kmspb.CryptoKeyVersion_DISABLED {
		t.Fatalf("restore: %v %v", r, err)
	}
	if _, err := e.client.UpdateCryptoKeyVersion(e.ctx, &kmspb.UpdateCryptoKeyVersionRequest{
		CryptoKeyVersion: &kmspb.CryptoKeyVersion{Name: v1, State: kmspb.CryptoKeyVersion_ENABLED}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"state"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client.Decrypt(e.ctx, &kmspb.DecryptRequest{Name: k.Name, Ciphertext: enc.Ciphertext, AdditionalAuthenticatedData: []byte("user-1")}); err != nil {
		t.Errorf("decrypt after restore: %v", err)
	}
	e.client.DestroyCryptoKeyVersion(e.ctx, &kmspb.DestroyCryptoKeyVersionRequest{Name: v1})
	e.clock.advance(24*time.Hour - time.Second)
	if v, _ := e.client.GetCryptoKeyVersion(e.ctx, &kmspb.GetCryptoKeyVersionRequest{Name: v1}); v.State != kmspb.CryptoKeyVersion_DESTROY_SCHEDULED {
		t.Errorf("destroyed early: %v", v.State)
	}
	e.clock.advance(time.Second)
	if v, _ := e.client.GetCryptoKeyVersion(e.ctx, &kmspb.GetCryptoKeyVersionRequest{Name: v1}); v.State != kmspb.CryptoKeyVersion_DESTROYED || v.DestroyEventTime == nil {
		t.Errorf("after the delay: %v", v)
	}
	if _, err := e.client.RestoreCryptoKeyVersion(e.ctx, &kmspb.RestoreCryptoKeyVersionRequest{Name: v1}); code(err) != codes.FailedPrecondition {
		t.Errorf("restore a destroyed version: %v", err)
	}
	// Its key material is gone from disk, not just marked.
	var gone bool
	e.svc.mu.Lock()
	e.svc.dbs["my-project"].QueryRow(`SELECT material IS NULL FROM kms_versions WHERE name = ?`, v1).Scan(&gone)
	e.svc.mu.Unlock()
	if !gone {
		t.Error("a destroyed version's material is still stored")
	}

	// The version list filters by state, as Terraform's destroy does.
	it := e.client.ListCryptoKeyVersions(e.ctx, &kmspb.ListCryptoKeyVersionsRequest{Parent: k.Name, Filter: "state:ENABLED OR state:DISABLED"})
	var live []string
	for {
		v, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		live = append(live, v.Name[strings.LastIndex(v.Name, "/")+1:])
	}
	if strings.Join(live, ",") != "2,3" {
		t.Errorf("live versions: %v", live)
	}

	// Keys survive a restart, material included.
	e.close()
	e.open()
	if dec, err := e.client.Decrypt(e.ctx, &kmspb.DecryptRequest{Name: k.Name, Ciphertext: enc2.Ciphertext}); err != nil || string(dec.Plaintext) != "new" {
		t.Errorf("after a restart: %v %v", dec, err)
	}

	// A key can be deleted once every version is destroyed.
	if _, err := e.client.DeleteCryptoKey(e.ctx, &kmspb.DeleteCryptoKeyRequest{Name: k.Name}); code(err) != codes.FailedPrecondition {
		t.Errorf("delete with live versions: %v", err)
	}
	if _, err := e.client.UpdateCryptoKey(e.ctx, &kmspb.UpdateCryptoKeyRequest{CryptoKey: &kmspb.CryptoKey{Name: k.Name},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"rotation_period", "next_rotation_time"}}}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"2", "3"} {
		e.client.DestroyCryptoKeyVersion(e.ctx, &kmspb.DestroyCryptoKeyVersionRequest{Name: k.Name + "/cryptoKeyVersions/" + n})
	}
	e.clock.advance(24 * time.Hour)
	op, err := e.client.DeleteCryptoKey(e.ctx, &kmspb.DeleteCryptoKeyRequest{Name: k.Name})
	if err != nil || !op.Done() {
		t.Fatalf("delete: %v", err)
	}
	if _, err := e.client.GetCryptoKey(e.ctx, &kmspb.GetCryptoKeyRequest{Name: k.Name}); code(err) != codes.NotFound {
		t.Errorf("after delete: %v", err)
	}
}

func publicKey(t *testing.T, e *env, version string) any {
	t.Helper()
	p, err := e.client.GetPublicKey(e.ctx, &kmspb.GetPublicKeyRequest{Name: version})
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(p.Pem))
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func TestAsymmetricAndMAC(t *testing.T) {
	e := newEnv(t)
	ring := e.ring("signing")
	signer := e.key(ring, "release", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ASYMMETRIC_SIGN,
		VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_EC_SIGN_P256_SHA256}})
	if signer.Primary != nil {
		t.Errorf("an asymmetric key has no primary: %v", signer.Primary)
	}
	v := signer.Name + "/cryptoKeyVersions/1"
	sum := sha256.Sum256([]byte("artifact"))
	sig, err := e.client.AsymmetricSign(e.ctx, &kmspb.AsymmetricSignRequest{Name: v, Digest: &kmspb.Digest{Digest: &kmspb.Digest_Sha256{Sha256: sum[:]}}})
	if err != nil {
		t.Fatal(err)
	}
	if !ecdsa.VerifyASN1(publicKey(t, e, v).(*ecdsa.PublicKey), sum[:], sig.Signature) {
		t.Error("signature doesn't verify")
	}
	// Data is hashed for you.
	sig, _ = e.client.AsymmetricSign(e.ctx, &kmspb.AsymmetricSignRequest{Name: v, Data: []byte("artifact")})
	if !ecdsa.VerifyASN1(publicKey(t, e, v).(*ecdsa.PublicKey), sum[:], sig.Signature) {
		t.Error("signature over data doesn't verify")
	}
	if _, err := e.client.AsymmetricSign(e.ctx, &kmspb.AsymmetricSignRequest{Name: v, Digest: &kmspb.Digest{Digest: &kmspb.Digest_Sha256{Sha256: sum[:8]}}}); code(err) != codes.InvalidArgument {
		t.Errorf("short digest: %v", err)
	}
	if _, err := e.client.Encrypt(e.ctx, &kmspb.EncryptRequest{Name: signer.Name, Plaintext: []byte("x")}); code(err) != codes.FailedPrecondition {
		t.Errorf("encrypt with a signing key: %v", err)
	}
	sym := e.key(ring, "sym", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT})
	if _, err := e.client.MacSign(e.ctx, &kmspb.MacSignRequest{Name: sym.Primary.Name, Data: []byte("x")}); code(err) != codes.FailedPrecondition {
		t.Errorf("MAC with an encryption key: %v", err)
	}

	dk := e.key(ring, "inbox", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ASYMMETRIC_DECRYPT,
		VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_RSA_DECRYPT_OAEP_2048_SHA256}})
	dv := dk.Name + "/cryptoKeyVersions/1"
	ct, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, publicKey(t, e, dv).(*rsa.PublicKey), []byte("hello"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := e.client.AsymmetricDecrypt(e.ctx, &kmspb.AsymmetricDecryptRequest{Name: dv, Ciphertext: ct}); err != nil || string(out.Plaintext) != "hello" {
		t.Errorf("asymmetric decrypt: %v %v", out, err)
	}

	mk := e.key(ring, "webhooks", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_MAC,
		VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_HMAC_SHA256}})
	mv := mk.Name + "/cryptoKeyVersions/1"
	m, err := e.client.MacSign(e.ctx, &kmspb.MacSignRequest{Name: mv, Data: []byte("payload")})
	if err != nil || len(m.Mac) != 32 {
		t.Fatalf("mac sign: %v %v", m, err)
	}
	if ok, _ := e.client.MacVerify(e.ctx, &kmspb.MacVerifyRequest{Name: mv, Data: []byte("payload"), Mac: m.Mac}); !ok.Success {
		t.Error("MAC doesn't verify")
	}
	if ok, _ := e.client.MacVerify(e.ctx, &kmspb.MacVerifyRequest{Name: mv, Data: []byte("tampered"), Mac: m.Mac}); ok.Success {
		t.Error("MAC verifies other data")
	}

	if _, err := e.client.CreateCryptoKey(e.ctx, &kmspb.CreateCryptoKeyRequest{Parent: loc + "/keyRings/missing", CryptoKeyId: "k",
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}}); code(err) != codes.NotFound {
		t.Errorf("key in a missing ring: %v", err)
	}
	if r, err := e.client.GenerateRandomBytes(e.ctx, &kmspb.GenerateRandomBytesRequest{Location: loc, LengthBytes: 32}); err != nil || len(r.Data) != 32 {
		t.Errorf("random bytes: %v %v", r, err)
	}
}

func TestUpdateAndIAM(t *testing.T) {
	e := newEnv(t)
	ring := e.ring("app")
	k := e.key(ring, "data", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT, Labels: map[string]string{"team": "a"},
		RotationSchedule: &kmspb.CryptoKey_RotationPeriod{RotationPeriod: durationpb.New(48 * time.Hour)}})
	// Turning rotation off, as Terraform does before it removes a key.
	upd, err := e.client.UpdateCryptoKey(e.ctx, &kmspb.UpdateCryptoKeyRequest{CryptoKey: &kmspb.CryptoKey{Name: k.Name},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"rotation_period", "next_rotation_time"}}})
	if err != nil || upd.GetRotationPeriod() != nil || upd.NextRotationTime != nil || upd.Labels["team"] != "a" {
		t.Fatalf("stop rotating: %v %v", upd, err)
	}
	// Purpose is fixed, even with a matching algorithm.
	if _, err := e.client.UpdateCryptoKey(e.ctx, &kmspb.UpdateCryptoKeyRequest{CryptoKey: &kmspb.CryptoKey{Name: k.Name, Purpose: kmspb.CryptoKey_MAC,
		VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_HMAC_SHA256}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"purpose", "version_template.algorithm"}}}); code(err) != codes.InvalidArgument {
		t.Errorf("purpose change: %v", err)
	}
	// Making another version primary.
	v2, _ := e.client.CreateCryptoKeyVersion(e.ctx, &kmspb.CreateCryptoKeyVersionRequest{Parent: k.Name})
	if p, err := e.client.UpdateCryptoKeyPrimaryVersion(e.ctx, &kmspb.UpdateCryptoKeyPrimaryVersionRequest{Name: k.Name, CryptoKeyVersionId: "2"}); err != nil || p.Primary.GetName() != v2.Name {
		t.Errorf("primary: %v %v", p, err)
	}

	// IAM on the key, over REST as Terraform calls it.
	body := `{"policy":{"bindings":[{"role":"roles/cloudkms.cryptoKeyEncrypterDecrypter","members":["serviceAccount:app@my-project.iam.gserviceaccount.com"]}]}}`
	res, err := http.Post(e.srv.URL+"/v1/"+k.Name+":setIamPolicy", "application/json", strings.NewReader(body))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("set policy: %v %v", res, err)
	}
	res.Body.Close()
	res, err = http.Get(e.srv.URL + "/v1/" + k.Name + ":getIamPolicy?options.requestedPolicyVersion=3")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(got), "cryptoKeyEncrypterDecrypter") {
		t.Errorf("get policy: %s", got)
	}
	res, _ = http.Get(e.srv.URL + "/v1/" + ring + "/cryptoKeys/missing:getIamPolicy")
	if res.StatusCode != 404 {
		t.Errorf("policy of a missing key: %d", res.StatusCode)
	}
}
