package kms

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestCiphertext(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	ct, err := sealCiphertext(key, 7, []byte("hello"), []byte("ctx"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte("hello")) {
		t.Fatal("plaintext in the ciphertext")
	}
	if n, err := ciphertextVersion(ct); err != nil || n != 7 {
		t.Errorf("version: %d %v", n, err)
	}
	if got, err := openCiphertext(key, ct, []byte("ctx")); err != nil || string(got) != "hello" {
		t.Errorf("open: %q %v", got, err)
	}
	if _, err := openCiphertext(key, ct, []byte("other")); err == nil {
		t.Error("opened with other additional data")
	}
	if _, err := openCiphertext(bytes.Repeat([]byte{2}, 32), ct, []byte("ctx")); err == nil {
		t.Error("opened with another key")
	}
	for _, bad := range [][]byte{nil, []byte("LSK1"), append([]byte("XXXX"), ct[4:]...)} {
		if _, err := ciphertextVersion(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func digest(h crypto.Hash, data []byte) []byte {
	x := hasher(h)
	x.Write(data)
	return x.Sum(nil)
}

// Each signing family produces signatures the standard library verifies
// with the public key KMS hands out.
func TestSignVerifies(t *testing.T) {
	data := []byte("release v1.2.3")
	for _, a := range []alg{kmspb.CryptoKeyVersion_EC_SIGN_P256_SHA256, kmspb.CryptoKeyVersion_EC_SIGN_P384_SHA384,
		kmspb.CryptoKeyVersion_RSA_SIGN_PSS_2048_SHA256, kmspb.CryptoKeyVersion_RSA_SIGN_PKCS1_2048_SHA256, kmspb.CryptoKeyVersion_EC_SIGN_ED25519} {
		spec := algorithms[a]
		material, err := spec.generate()
		if err != nil {
			t.Fatal(err)
		}
		input := data
		if spec.hash != 0 {
			input = digest(spec.hash, data)
		}
		sig, err := signDigest(spec, material, input)
		if err != nil {
			t.Fatal(a, err)
		}
		p, err := publicPEM(material)
		if err != nil {
			t.Fatal(err)
		}
		block, _ := pem.Decode([]byte(p))
		pub, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		ok := false
		switch k := pub.(type) {
		case *ecdsa.PublicKey:
			ok = ecdsa.VerifyASN1(k, input, sig)
		case ed25519.PublicKey:
			ok = ed25519.Verify(k, data, sig)
		case *rsa.PublicKey:
			if spec.pss {
				ok = rsa.VerifyPSS(k, spec.hash, input, sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) == nil
			} else {
				ok = rsa.VerifyPKCS1v15(k, spec.hash, input, sig) == nil
			}
		}
		if !ok {
			t.Errorf("%s: signature doesn't verify", a)
		}
	}
}

func TestDecryptOAEP(t *testing.T) {
	for _, a := range []alg{kmspb.CryptoKeyVersion_RSA_DECRYPT_OAEP_2048_SHA256, kmspb.CryptoKeyVersion_RSA_DECRYPT_OAEP_2048_SHA1} {
		spec := algorithms[a]
		material, _ := spec.generate()
		p, _ := publicPEM(material)
		block, _ := pem.Decode([]byte(p))
		pub, _ := x509.ParsePKIXPublicKey(block.Bytes)
		ct, err := rsa.EncryptOAEP(hasher(spec.hash), rand.Reader, pub.(*rsa.PublicKey), []byte("db password"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := decryptOAEP(spec, material, ct); err != nil || string(got) != "db password" {
			t.Errorf("%s: %q %v", a, got, err)
		}
	}
}

func TestAlgorithmTable(t *testing.T) {
	// Every algorithm states its purpose and how to make material; hashes
	// match the name where one is named.
	for a, spec := range algorithms {
		if spec.generate == nil || spec.purpose == 0 {
			t.Errorf("%s: incomplete", a)
		}
		if spec.purpose == mac && spec.hash == 0 {
			t.Errorf("%s: a MAC without a hash", a)
		}
	}
	m := macSign(algorithms[kmspb.CryptoKeyVersion_HMAC_SHA512], []byte("k"), []byte("d"))
	if len(m) != 64 {
		t.Errorf("HMAC-SHA512 is %d bytes", len(m))
	}
}

func TestFillKeyDefaults(t *testing.T) {
	k := &kmspb.CryptoKey{Purpose: encrypt}
	if err := fillKeyDefaults(k); err != nil {
		t.Fatal(err)
	}
	if k.VersionTemplate.Algorithm != kmspb.CryptoKeyVersion_GOOGLE_SYMMETRIC_ENCRYPTION || k.VersionTemplate.ProtectionLevel != kmspb.ProtectionLevel_SOFTWARE ||
		k.DestroyScheduledDuration.AsDuration() != defaultDestroyDelay {
		t.Errorf("defaults: %v", k)
	}
	day := &kmspb.CryptoKey_RotationPeriod{RotationPeriod: durpb(86400)}
	hour := &kmspb.CryptoKey_RotationPeriod{RotationPeriod: durpb(3600)}
	bad := []*kmspb.CryptoKey{
		{},
		{Purpose: sign}, // needs an algorithm
		{Purpose: sign, VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_HMAC_SHA256}},
		{Purpose: encrypt, RotationSchedule: hour},
		{Purpose: sign, VersionTemplate: &kmspb.CryptoKeyVersionTemplate{Algorithm: kmspb.CryptoKeyVersion_EC_SIGN_P256_SHA256}, RotationSchedule: day},
		{Purpose: encrypt, VersionTemplate: &kmspb.CryptoKeyVersionTemplate{ProtectionLevel: kmspb.ProtectionLevel_EXTERNAL}},
		{Purpose: kmspb.CryptoKey_RAW_ENCRYPT_DECRYPT},
	}
	for _, b := range bad {
		if err := fillKeyDefaults(b); err == nil {
			t.Errorf("accepted %v", b)
		}
	}
	if err := fillKeyDefaults(&kmspb.CryptoKey{Purpose: encrypt, RotationSchedule: day}); err != nil {
		t.Errorf("daily rotation: %v", err)
	}
}

func durpb(seconds int64) *durationpb.Duration { return &durationpb.Duration{Seconds: seconds} }
