package kms

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func TestRawEncryptRoundTrips(t *testing.T) {
	e := newEnv(t)
	ring := e.ring("raw")
	for _, c := range []struct {
		algo kmspb.CryptoKeyVersion_CryptoKeyVersionAlgorithm
		size int
		pt   []byte
	}{
		{kmspb.CryptoKeyVersion_AES_128_GCM, 16, []byte("any length")},
		{kmspb.CryptoKeyVersion_AES_256_GCM, 32, []byte("any length")},
		{kmspb.CryptoKeyVersion_AES_128_CBC, 16, bytes.Repeat([]byte("0123456789abcdef"), 3)},
		{kmspb.CryptoKeyVersion_AES_256_CBC, 32, bytes.Repeat([]byte("0123456789abcdef"), 3)},
		{kmspb.CryptoKeyVersion_AES_128_CTR, 16, []byte("a stream, so any length")},
		{kmspb.CryptoKeyVersion_AES_256_CTR, 32, []byte("a stream, so any length")},
	} {
		t.Run(c.algo.String(), func(t *testing.T) {
			key := e.key(ring, strings.ToLower(c.algo.String()), &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_RAW_ENCRYPT_DECRYPT,
				VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: c.algo}})
			ver := key.Name + "/cryptoKeyVersions/1"
			aad := []byte("context")
			if !strings.HasSuffix(c.algo.String(), "GCM") {
				aad = nil
			}
			enc, err := e.client.RawEncrypt(e.ctx, &kmspb.RawEncryptRequest{Name: ver, Plaintext: c.pt, AdditionalAuthenticatedData: aad})
			if err != nil {
				t.Fatal(err)
			}
			if len(enc.InitializationVector) == 0 || bytes.Contains(enc.Ciphertext, c.pt) {
				t.Fatalf("response: %v", enc)
			}
			dec, err := e.client.RawDecrypt(e.ctx, &kmspb.RawDecryptRequest{Name: ver, Ciphertext: enc.Ciphertext, AdditionalAuthenticatedData: aad,
				InitializationVector: enc.InitializationVector, TagLength: enc.TagLength})
			if err != nil || !bytes.Equal(dec.Plaintext, c.pt) {
				t.Fatalf("decrypt: %q %v", dec.GetPlaintext(), err)
			}
			// The ciphertext is the bare AES output: it decrypts outside gcp-local.
			e.svc.mu.Lock()
			db, _, v, _, err := e.svc.versionFor(ver)
			e.svc.mu.Unlock()
			if err != nil || db == nil || len(v.material) != c.size {
				t.Fatalf("key material: %d bytes, %v", len(v.material), err)
			}
			plain, err := rawOpen(algorithms[c.algo].raw, v.material, enc.InitializationVector, enc.Ciphertext, aad, int(enc.TagLength))
			if err != nil || !bytes.Equal(plain, c.pt) {
				t.Errorf("independent decrypt: %q %v", plain, err)
			}
			// A key of this purpose isn't for Encrypt.
			if _, err := e.client.Encrypt(e.ctx, &kmspb.EncryptRequest{Name: key.Name, Plaintext: c.pt}); err == nil {
				t.Error("Encrypt worked on a raw key")
			}
		})
	}

	key := e.key(ring, "gcm", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_RAW_ENCRYPT_DECRYPT,
		VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_AES_256_GCM}})
	ver := key.Name + "/cryptoKeyVersions/1"
	iv := bytes.Repeat([]byte{7}, 12)
	enc, err := e.client.RawEncrypt(e.ctx, &kmspb.RawEncryptRequest{Name: ver, Plaintext: []byte("x"), InitializationVector: iv, AdditionalAuthenticatedData: []byte("a")})
	if err != nil || !bytes.Equal(enc.InitializationVector, iv) || enc.TagLength != 16 {
		t.Fatalf("given IV: %v %v", enc, err)
	}
	for name, req := range map[string]*kmspb.RawDecryptRequest{
		"wrong aad": {Name: ver, Ciphertext: enc.Ciphertext, InitializationVector: iv, AdditionalAuthenticatedData: []byte("b")},
		"wrong iv":  {Name: ver, Ciphertext: enc.Ciphertext, InitializationVector: bytes.Repeat([]byte{8}, 12), AdditionalAuthenticatedData: []byte("a")},
		"short iv":  {Name: ver, Ciphertext: enc.Ciphertext, InitializationVector: iv[:8], AdditionalAuthenticatedData: []byte("a")},
		"bad tag":   {Name: ver, Ciphertext: enc.Ciphertext, InitializationVector: iv, AdditionalAuthenticatedData: []byte("a"), TagLength: 8},
	} {
		if _, err := e.client.RawDecrypt(e.ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A shorter tag round-trips when it's named again.
	enc, err = e.client.RawEncrypt(e.ctx, &kmspb.RawEncryptRequest{Name: ver, Plaintext: []byte("x")})
	if err != nil {
		t.Fatal(err)
	}
	cbc := e.key(ring, "cbc", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_RAW_ENCRYPT_DECRYPT,
		VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_AES_128_CBC}})
	if _, err := e.client.RawEncrypt(e.ctx, &kmspb.RawEncryptRequest{Name: cbc.Name + "/cryptoKeyVersions/1", Plaintext: []byte("short")}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("CBC without padding: %v", err)
	}
	if _, err := e.client.RawEncrypt(e.ctx, &kmspb.RawEncryptRequest{Name: cbc.Name + "/cryptoKeyVersions/1", Plaintext: bytes.Repeat([]byte("a"), 16), AdditionalAuthenticatedData: []byte("aad")}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("CBC with additional data: %v", err)
	}
	// An algorithm for another purpose is refused.
	if _, err := e.client.CreateCryptoKey(e.ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring, CryptoKeyId: "mismatch", CryptoKey: &kmspb.CryptoKey{
		Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT, VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_AES_256_GCM}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("raw algorithm on an ENCRYPT_DECRYPT key: %v", err)
	}
}

func TestPostQuantumSigning(t *testing.T) {
	e := newEnv(t)
	ring := e.ring("pq")
	for _, algo := range []kmspb.CryptoKeyVersion_CryptoKeyVersionAlgorithm{
		kmspb.CryptoKeyVersion_PQ_SIGN_ML_DSA_44, kmspb.CryptoKeyVersion_PQ_SIGN_ML_DSA_65,
		kmspb.CryptoKeyVersion_PQ_SIGN_ML_DSA_87, kmspb.CryptoKeyVersion_PQ_SIGN_SLH_DSA_SHA2_128S,
	} {
		t.Run(algo.String(), func(t *testing.T) {
			key := e.key(ring, strings.ToLower(algo.String()), &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ASYMMETRIC_SIGN,
				VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: algo, ProtectionLevel: kmspb.ProtectionLevel_HSM}})
			ver := key.Name + "/cryptoKeyVersions/1"
			pub, err := e.client.GetPublicKey(e.ctx, &kmspb.GetPublicKeyRequest{Name: ver})
			if err != nil {
				t.Fatal(err)
			}
			if pub.PublicKeyFormat != kmspb.PublicKey_NIST_PQC || pub.Pem != "" || len(pub.GetPublicKey().GetData()) == 0 || pub.Algorithm != algo ||
				pub.GetPublicKey().GetCrc32CChecksum().GetValue() != crc(pub.PublicKey.Data) {
				t.Fatalf("public key: %v", pub)
			}
			data := []byte("sign this")
			sig, err := e.client.AsymmetricSign(e.ctx, &kmspb.AsymmetricSignRequest{Name: ver, Data: data})
			if err != nil {
				t.Fatal(err)
			}
			pq := algorithms[algo].pq
			if !pq.verify(pub.PublicKey.Data, data, sig.Signature) {
				t.Error("the signature doesn't verify with the public key")
			}
			if pq.verify(pub.PublicKey.Data, []byte("another message"), sig.Signature) {
				t.Error("the signature verified for other data")
			}
			if _, err := e.client.AsymmetricSign(e.ctx, &kmspb.AsymmetricSignRequest{Name: ver, Digest: &kmspb.Digest{Digest: &kmspb.Digest_Sha256{Sha256: make([]byte, 32)}}}); status.Code(err) != codes.InvalidArgument {
				t.Errorf("digest: %v", err)
			}
			if _, err := e.client.GetPublicKey(e.ctx, &kmspb.GetPublicKeyRequest{Name: ver, PublicKeyFormat: kmspb.PublicKey_PEM}); status.Code(err) != codes.InvalidArgument {
				t.Errorf("PEM format: %v", err)
			}
		})
	}
	// A classical key refuses the PQ format.
	ec := e.key(ring, "ec", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ASYMMETRIC_SIGN, VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_EC_SIGN_P256_SHA256}})
	if _, err := e.client.GetPublicKey(e.ctx, &kmspb.GetPublicKeyRequest{Name: ec.Name + "/cryptoKeyVersions/1", PublicKeyFormat: kmspb.PublicKey_NIST_PQC}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("NIST_PQC for an EC key: %v", err)
	}
}

// RFC 5649, section 6.
func TestKeyWrapWithPadding(t *testing.T) {
	kek, _ := hex.DecodeString("5840df6e29b02af1ab493b705bf16ea1ae8338f4dcc176a8")
	for _, c := range []struct{ plain, wrapped string }{
		{"c37b7e6492584340bed12207808941155068f738", "138bdeaa9b8fa7fc61f97742e72248ee5ae6ae5360d1ae6a5f54f373fa543b6a"},
		{"466f7250617369", "afbeb0f07dfbf5419200f2ccb50bb24f"},
	} {
		plain, _ := hex.DecodeString(c.plain)
		got, err := kwpWrap(kek, plain)
		if err != nil || hex.EncodeToString(got) != c.wrapped {
			t.Errorf("wrap %s: %x %v", c.plain, got, err)
		}
		back, err := kwpUnwrap(kek, got)
		if err != nil || !bytes.Equal(back, plain) {
			t.Errorf("unwrap %s: %x %v", c.plain, back, err)
		}
	}
	if _, err := kwpUnwrap(kek, make([]byte, 24)); err == nil {
		t.Error("garbage unwrapped")
	}
}

// wrapForImport wraps key material for an import job as a client would: with
// the job's public key, by its method.
func wrapForImport(t *testing.T, job *kmspb.ImportJob, material []byte) []byte {
	t.Helper()
	block, _ := pem.Decode([]byte(job.PublicKey.Pem))
	if block == nil {
		t.Fatalf("no public key: %v", job)
	}
	pk, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	pub := pk.(*rsa.PublicKey)
	m := importMethods[job.ImportMethod]
	h := sha256.New
	if m.hash == crypto.SHA1 {
		h = sha1.New
	}
	if !m.aes {
		out, err := rsa.EncryptOAEP(h(), rand.Reader, pub, material, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	eph := make([]byte, 32)
	rand.Read(eph)
	head, err := rsa.EncryptOAEP(h(), rand.Reader, pub, eph, nil)
	if err != nil {
		t.Fatal(err)
	}
	tail, err := kwpWrap(eph, material)
	if err != nil {
		t.Fatal(err)
	}
	return append(head, tail...)
}

func (e *env) importJob(ring, id string, method kmspb.ImportJob_ImportMethod, level kmspb.ProtectionLevel) *kmspb.ImportJob {
	e.t.Helper()
	job, err := e.client.CreateImportJob(e.ctx, &kmspb.CreateImportJobRequest{Parent: ring, ImportJobId: id,
		ImportJob: &kmspb.ImportJob{ImportMethod: method, ProtectionLevel: level}})
	if err != nil {
		e.t.Fatal(err)
	}
	return job
}

// importKey makes a key for imports: its versions come from import jobs only.
func (e *env) importKey(ring, id string, k *kmspb.CryptoKey) *kmspb.CryptoKey {
	e.t.Helper()
	got, err := e.client.CreateCryptoKey(e.ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring, CryptoKeyId: id, CryptoKey: k, SkipInitialVersionCreation: true})
	if err != nil {
		e.t.Fatal(err)
	}
	return got
}

func (e *env) importVersion(key string, algo kmspb.CryptoKeyVersion_CryptoKeyVersionAlgorithm, job *kmspb.ImportJob, wrapped []byte) (*kmspb.CryptoKeyVersion, error) {
	return e.client.ImportCryptoKeyVersion(e.ctx, &kmspb.ImportCryptoKeyVersionRequest{Parent: key, Algorithm: algo, ImportJob: job.Name,
		WrappedKeyMaterial: &kmspb.ImportCryptoKeyVersionRequest_RsaAesWrappedKey{RsaAesWrappedKey: wrapped}})
}

func TestImportJobImportsAESKey(t *testing.T) {
	e := newEnv(t)
	ring := e.ring("imports")
	material := bytes.Repeat([]byte{0x42}, 32)
	for _, method := range []kmspb.ImportJob_ImportMethod{
		kmspb.ImportJob_RSA_OAEP_3072_SHA1_AES_256, kmspb.ImportJob_RSA_OAEP_3072_SHA256_AES_256, kmspb.ImportJob_RSA_OAEP_3072_SHA256,
	} {
		t.Run(method.String(), func(t *testing.T) {
			id := strings.ToLower(method.String())
			job := e.importJob(ring, id, method, kmspb.ProtectionLevel_SOFTWARE)
			if job.State != kmspb.ImportJob_ACTIVE || job.PublicKey.GetPem() == "" || !job.ExpireTime.AsTime().Equal(e.clock.now().Add(3*24*time.Hour)) {
				t.Fatalf("job: %v", job)
			}
			// A symmetric key: the imported version becomes its primary, and Decrypt opens
			// what was sealed with the same key material outside gcp-local.
			key := e.importKey(ring, "sym-"+id, &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT, ImportOnly: true})
			ver, err := e.importVersion(key.Name, kmspb.CryptoKeyVersion_GOOGLE_SYMMETRIC_ENCRYPTION, job, wrapForImport(t, job, material))
			if err != nil {
				t.Fatal(err)
			}
			if ver.State != kmspb.CryptoKeyVersion_ENABLED || ver.ImportJob != job.Name || ver.ImportTime == nil || ver.Name != key.Name+"/cryptoKeyVersions/1" {
				t.Errorf("version: %v", ver)
			}
			got, err := e.client.GetCryptoKey(e.ctx, &kmspb.GetCryptoKeyRequest{Name: key.Name})
			if err != nil || got.Primary.GetName() != ver.Name {
				t.Errorf("primary: %v %v", got.GetPrimary(), err)
			}
			sealed, err := sealCiphertext(material, 1, []byte("secret from outside"), nil)
			if err != nil {
				t.Fatal(err)
			}
			dec, err := e.client.Decrypt(e.ctx, &kmspb.DecryptRequest{Name: key.Name, Ciphertext: sealed})
			if err != nil || string(dec.Plaintext) != "secret from outside" {
				t.Fatalf("decrypt with the imported key: %q %v", dec.GetPlaintext(), err)
			}
			enc, err := e.client.Encrypt(e.ctx, &kmspb.EncryptRequest{Name: key.Name, Plaintext: []byte("and back")})
			if err != nil {
				t.Fatal(err)
			}
			if plain, err := openCiphertext(material, enc.Ciphertext, nil); err != nil || string(plain) != "and back" {
				t.Errorf("decrypt outside: %q %v", plain, err)
			}
		})
	}

	// A raw AES key: the ciphertext KMS makes decrypts with the imported bytes.
	job := e.importJob(ring, "raw", kmspb.ImportJob_RSA_OAEP_3072_SHA256_AES_256, kmspb.ProtectionLevel_SOFTWARE)
	rawKey := e.importKey(ring, "raw", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_RAW_ENCRYPT_DECRYPT, ImportOnly: true,
		VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_AES_256_GCM}})
	ver, err := e.importVersion(rawKey.Name, kmspb.CryptoKeyVersion_AES_256_GCM, job, wrapForImport(t, job, material))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := e.client.RawEncrypt(e.ctx, &kmspb.RawEncryptRequest{Name: ver.Name, Plaintext: []byte("raw secret")})
	if err != nil {
		t.Fatal(err)
	}
	block, _ := aes.NewCipher(material)
	g, _ := cipher.NewGCM(block)
	if plain, err := g.Open(nil, enc.InitializationVector, enc.Ciphertext, nil); err != nil || string(plain) != "raw secret" {
		t.Errorf("decrypt with the imported bytes: %q %v", plain, err)
	}

	// An RSA signing key imports as PKCS #8, and its signatures verify with its own public key.
	pk, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(pk)
	rsaJob := e.importJob(ring, "rsa", kmspb.ImportJob_RSA_OAEP_3072_SHA256_AES_256, kmspb.ProtectionLevel_SOFTWARE)
	signKey := e.importKey(ring, "sign", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ASYMMETRIC_SIGN,
		VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_RSA_SIGN_PKCS1_2048_SHA256}})
	sv, err := e.importVersion(signKey.Name, kmspb.CryptoKeyVersion_RSA_SIGN_PKCS1_2048_SHA256, rsaJob, wrapForImport(t, rsaJob, der))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("doc"))
	sig, err := e.client.AsymmetricSign(e.ctx, &kmspb.AsymmetricSignRequest{Name: sv.Name, Digest: &kmspb.Digest{Digest: &kmspb.Digest_Sha256{Sha256: digest[:]}}})
	if err != nil || rsa.VerifyPKCS1v15(&pk.PublicKey, crypto.SHA256, digest[:], sig.Signature) != nil {
		t.Errorf("signature with the imported key: %v", err)
	}
	// Direct RSA-OAEP can't carry an RSA key (too long), as Google says: a wrapped blob that size fails.
	direct := e.importJob(ring, "direct", kmspb.ImportJob_RSA_OAEP_3072_SHA256, kmspb.ProtectionLevel_SOFTWARE)
	if _, err := e.importVersion(signKey.Name, kmspb.CryptoKeyVersion_RSA_SIGN_PKCS1_2048_SHA256, direct, make([]byte, 384)); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an RSA key through RSA-OAEP: %v", err)
	}

	// Refusals.
	sym := e.importKey(ring, "refusals", &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT})
	short := wrapForImport(t, job, material[:16])
	for name, c := range map[string]struct {
		algo kmspb.CryptoKeyVersion_CryptoKeyVersionAlgorithm
		job  *kmspb.ImportJob
		wrap []byte
		want codes.Code
	}{
		"a 16-byte key for a 32-byte algorithm": {kmspb.CryptoKeyVersion_GOOGLE_SYMMETRIC_ENCRYPTION, job, short, codes.InvalidArgument},
		"another purpose's algorithm":           {kmspb.CryptoKeyVersion_RSA_SIGN_PKCS1_2048_SHA256, job, short, codes.InvalidArgument},
		"wrapped for another job":               {kmspb.CryptoKeyVersion_GOOGLE_SYMMETRIC_ENCRYPTION, rsaJob, wrapForImport(t, job, material), codes.InvalidArgument},
		"garbage":                               {kmspb.CryptoKeyVersion_GOOGLE_SYMMETRIC_ENCRYPTION, job, make([]byte, 600), codes.InvalidArgument},
	} {
		if _, err := e.importVersion(sym.Name, c.algo, c.job, c.wrap); status.Code(err) != c.want {
			t.Errorf("%s: %v", name, err)
		}
	}
	hsm := e.importJob(ring, "hsm", kmspb.ImportJob_RSA_OAEP_3072_SHA256_AES_256, kmspb.ProtectionLevel_HSM)
	if _, err := e.importVersion(sym.Name, kmspb.CryptoKeyVersion_GOOGLE_SYMMETRIC_ENCRYPTION, hsm, wrapForImport(t, hsm, material)); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("an HSM job for a software key: %v", err)
	}
	if _, err := e.client.CreateImportJob(e.ctx, &kmspb.CreateImportJobRequest{Parent: ring, ImportJobId: "hpke",
		ImportJob: &kmspb.ImportJob{ImportMethod: kmspb.ImportJob_HPKE_KEM_ML_KEM_768_HKDF_SHA256_AES_256_GCM, ProtectionLevel: kmspb.ProtectionLevel_SOFTWARE}}); status.Code(err) != codes.Unimplemented {
		t.Errorf("HPKE import method: %v", err)
	}
	if _, err := e.client.CreateImportJob(e.ctx, &kmspb.CreateImportJobRequest{Parent: ring, ImportJobId: "raw",
		ImportJob: &kmspb.ImportJob{ImportMethod: kmspb.ImportJob_RSA_OAEP_3072_SHA256, ProtectionLevel: kmspb.ProtectionLevel_SOFTWARE}}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("a duplicate job: %v", err)
	}
	// Import-only keys have no initial version, and generate none.
	if _, err := e.client.CreateCryptoKey(e.ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring, CryptoKeyId: "nope", CryptoKey: &kmspb.CryptoKey{
		Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT, ImportOnly: true}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("import-only key with an initial version: %v", err)
	}
	if _, err := e.client.CreateCryptoKeyVersion(e.ctx, &kmspb.CreateCryptoKeyVersionRequest{Parent: rawKey.Name}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a generated version of an import-only key: %v", err)
	}

	// Import jobs list and get; after three days one expires, loses its public key, and can't import.
	list, err := e.client.ListImportJobs(e.ctx, &kmspb.ListImportJobsRequest{Parent: ring}).Next()
	if err != nil || list.State != kmspb.ImportJob_ACTIVE {
		t.Fatalf("list: %v %v", list, err)
	}
	e.clock.advance(3*24*time.Hour - time.Second)
	if got, err := e.client.GetImportJob(e.ctx, &kmspb.GetImportJobRequest{Name: job.Name}); err != nil || got.State != kmspb.ImportJob_ACTIVE {
		t.Fatalf("a second before expiry: %v %v", got, err)
	}
	e.clock.advance(time.Second)
	got, err := e.client.GetImportJob(e.ctx, &kmspb.GetImportJobRequest{Name: job.Name})
	if err != nil || got.State != kmspb.ImportJob_EXPIRED || got.PublicKey != nil || got.ExpireEventTime == nil {
		t.Fatalf("expired: %v %v", got, err)
	}
	if _, err := e.importVersion(sym.Name, kmspb.CryptoKeyVersion_GOOGLE_SYMMETRIC_ENCRYPTION, job, wrapForImport(t, &kmspb.ImportJob{ImportMethod: job.ImportMethod, PublicKey: rsaJob.PublicKey}, material)); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("an expired job: %v", err)
	}
	// The expired state and the dropped key survive a restart.
	e.close()
	e.open()
	if got, err := e.client.GetImportJob(e.ctx, &kmspb.GetImportJobRequest{Name: job.Name}); err != nil || got.State != kmspb.ImportJob_EXPIRED {
		t.Errorf("after restart: %v %v", got, err)
	}
}

func TestAutokey(t *testing.T) {
	e := newEnv(t)
	dial := func() (*kms.AutokeyClient, *kms.AutokeyAdminClient) {
		opts := []option.ClientOption{option.WithEndpoint(e.srv.Listener.Addr().String()), option.WithoutAuthentication(),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
		a, err := kms.NewAutokeyClient(e.ctx, opts...)
		if err != nil {
			t.Fatal(err)
		}
		ad, err := kms.NewAutokeyAdminClient(e.ctx, opts...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close(); ad.Close() })
		return a, ad
	}
	autokey, admin := dial()
	const resourceLoc = "projects/app-project/locations/europe-west1"
	create := func(id, selector string) (*kmspb.KeyHandle, error) {
		op, err := autokey.CreateKeyHandle(e.ctx, &kmspb.CreateKeyHandleRequest{Parent: resourceLoc, KeyHandleId: id,
			KeyHandle: &kmspb.KeyHandle{ResourceTypeSelector: selector}})
		if err != nil {
			return nil, err
		}
		return op.Wait(e.ctx)
	}

	// Without a config, there's nowhere to make keys.
	if _, err := create("bucket-one", "storage.googleapis.com/Bucket"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("no config: %v", err)
	}
	cfg, err := admin.GetAutokeyConfig(e.ctx, &kmspb.GetAutokeyConfigRequest{Name: "projects/app-project/autokeyConfig"})
	if err != nil || cfg.State != kmspb.AutokeyConfig_UNINITIALIZED {
		t.Fatalf("default config: %v %v", cfg, err)
	}

	cfg, err = admin.UpdateAutokeyConfig(e.ctx, &kmspb.UpdateAutokeyConfigRequest{
		AutokeyConfig: &kmspb.AutokeyConfig{Name: "projects/app-project/autokeyConfig", KeyProject: "projects/key-project"},
		UpdateMask:    &fieldmaskpb.FieldMask{Paths: []string{"key_project"}}})
	if err != nil || cfg.State != kmspb.AutokeyConfig_ACTIVE || cfg.KeyProjectResolutionMode != kmspb.AutokeyConfig_KEY_PROJECT_RESOLUTION_MODE_UNSPECIFIED || cfg.Etag == "" {
		t.Fatalf("update config: %v %v", cfg, err)
	}
	eff, err := admin.ShowEffectiveAutokeyConfig(e.ctx, &kmspb.ShowEffectiveAutokeyConfigRequest{Parent: "projects/app-project"})
	if err != nil || eff.KeyProject != "projects/key-project" {
		t.Fatalf("effective: %v %v", eff, err)
	}

	h, err := create("bucket-one", "storage.googleapis.com/Bucket")
	if err != nil {
		t.Fatal(err)
	}
	wantKey := "projects/key-project/locations/europe-west1/keyRings/autokey/cryptoKeys/bucket-one"
	if h.Name != resourceLoc+"/keyHandles/bucket-one" || h.KmsKey != wantKey || h.ResourceTypeSelector != "storage.googleapis.com/Bucket" {
		t.Fatalf("handle: %v", h)
	}
	key, err := e.client.GetCryptoKey(e.ctx, &kmspb.GetCryptoKeyRequest{Name: wantKey})
	if err != nil || key.Purpose != kmspb.CryptoKey_ENCRYPT_DECRYPT || key.VersionTemplate.ProtectionLevel != kmspb.ProtectionLevel_HSM ||
		key.GetRotationPeriod().AsDuration() != 365*24*time.Hour || key.Primary == nil {
		t.Fatalf("key: %v %v", key, err)
	}
	// The key works.
	if _, err := e.client.Encrypt(e.ctx, &kmspb.EncryptRequest{Name: wantKey, Plaintext: []byte("x")}); err != nil {
		t.Errorf("encrypt with the autokey key: %v", err)
	}
	// A second handle shares the key ring; a handle without an ID gets a generated one.
	if _, err := create("disk-one", "compute.googleapis.com/Disk"); err != nil {
		t.Fatal(err)
	}
	gen, err := create("", "storage.googleapis.com/Bucket")
	if err != nil || len(gen.Name) < len(resourceLoc)+len("/keyHandles/")+30 {
		t.Fatalf("generated ID: %v %v", gen, err)
	}
	got, err := autokey.GetKeyHandle(e.ctx, &kmspb.GetKeyHandleRequest{Name: h.Name})
	if err != nil || got.KmsKey != wantKey {
		t.Errorf("get: %v %v", got, err)
	}
	it := autokey.ListKeyHandles(e.ctx, &kmspb.ListKeyHandlesRequest{Parent: resourceLoc, Filter: `resource_type_selector="compute.googleapis.com/Disk"`})
	if d, err := it.Next(); err != nil || d.Name != resourceLoc+"/keyHandles/disk-one" {
		t.Errorf("filtered list: %v %v", d, err)
	}
	if _, err := it.Next(); err == nil {
		t.Error("the filter let a bucket handle through")
	}
	for name, c := range map[string]struct {
		id, selector string
		want         codes.Code
	}{
		"duplicate":    {"bucket-one", "storage.googleapis.com/Bucket", codes.AlreadyExists},
		"no selector":  {"x", "", codes.InvalidArgument},
		"bad selector": {"x", "bucket", codes.InvalidArgument},
	} {
		if _, err := create(c.id, c.selector); status.Code(err) != c.want {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := autokey.GetKeyHandle(e.ctx, &kmspb.GetKeyHandleRequest{Name: resourceLoc + "/keyHandles/nope"}); status.Code(err) != codes.NotFound {
		t.Errorf("missing handle: %v", err)
	}

	// The resource project as key project, and a project that turns Autokey off.
	if _, err := admin.UpdateAutokeyConfig(e.ctx, &kmspb.UpdateAutokeyConfigRequest{
		AutokeyConfig: &kmspb.AutokeyConfig{Name: "projects/app-project/autokeyConfig", KeyProjectResolutionMode: kmspb.AutokeyConfig_RESOURCE_PROJECT},
		UpdateMask:    &fieldmaskpb.FieldMask{Paths: []string{"key_project", "key_project_resolution_mode"}}}); err != nil {
		t.Fatal(err)
	}
	h, err = create("own-project", "storage.googleapis.com/Bucket")
	if err != nil || !strings.HasPrefix(h.KmsKey, "projects/app-project/locations/europe-west1/keyRings/autokey/") {
		t.Errorf("resource project: %v %v", h, err)
	}
	if _, err := admin.UpdateAutokeyConfig(e.ctx, &kmspb.UpdateAutokeyConfigRequest{
		AutokeyConfig: &kmspb.AutokeyConfig{Name: "projects/app-project/autokeyConfig", KeyProject: "projects/key-project", KeyProjectResolutionMode: kmspb.AutokeyConfig_RESOURCE_PROJECT},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a key project with RESOURCE_PROJECT: %v", err)
	}
	if _, err := admin.UpdateAutokeyConfig(e.ctx, &kmspb.UpdateAutokeyConfigRequest{
		AutokeyConfig: &kmspb.AutokeyConfig{Name: "projects/app-project/autokeyConfig", KeyProjectResolutionMode: kmspb.AutokeyConfig_DISABLED}}); err != nil {
		t.Fatal(err)
	}
	if _, err := create("off", "storage.googleapis.com/Bucket"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("disabled: %v", err)
	}

	// A folder's config reaches the projects in it, unless the project has its own.
	if _, err := admin.UpdateAutokeyConfig(e.ctx, &kmspb.UpdateAutokeyConfigRequest{
		AutokeyConfig: &kmspb.AutokeyConfig{Name: "folders/123/autokeyConfig", KeyProject: "projects/folder-keys"}}); err != nil {
		t.Fatal(err)
	}
	e.svc.mu.Lock()
	db, err := e.svc.db("in-folder")
	if err == nil {
		_, err = db.Exec(`CREATE TABLE project_metadata (id INTEGER PRIMARY KEY, spec TEXT NOT NULL)`)
	}
	if err == nil {
		_, err = db.Exec(`INSERT INTO project_metadata (id, spec) VALUES (1, ?)`, `{"projectId":"in-folder","parent":{"type":"folder","id":"123"}}`)
	}
	e.svc.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if eff, err := admin.ShowEffectiveAutokeyConfig(e.ctx, &kmspb.ShowEffectiveAutokeyConfigRequest{Parent: "projects/in-folder"}); err != nil || eff.KeyProject != "projects/folder-keys" {
		t.Errorf("folder config: %v %v", eff, err)
	}
	if eff, err := admin.ShowEffectiveAutokeyConfig(e.ctx, &kmspb.ShowEffectiveAutokeyConfigRequest{Parent: "projects/elsewhere"}); err != nil || eff.KeyProject != "" {
		t.Errorf("a project outside the folder: %v %v", eff, err)
	}
	// Configs survive a restart.
	e.close()
	e.open()
	autokey, admin = dial()
	if cfg, err := admin.GetAutokeyConfig(e.ctx, &kmspb.GetAutokeyConfigRequest{Name: "folders/123/autokeyConfig"}); err != nil || cfg.KeyProject != "projects/folder-keys" {
		t.Errorf("folder config after restart: %v %v", cfg, err)
	}
	_ = autokey
	if _, err := admin.GetAutokeyConfig(e.ctx, &kmspb.GetAutokeyConfigRequest{Name: "organizations/1/autokeyConfig"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a bad config name: %v", err)
	}
}
