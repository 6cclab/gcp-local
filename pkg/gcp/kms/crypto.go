package kms

// The cryptography behind each algorithm gcp-local supports: generating
// key material, and using it. Pure functions of the material.

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
)

type alg = kmspb.CryptoKeyVersion_CryptoKeyVersionAlgorithm

// algorithm describes what gcp-local does for one algorithm.
type algorithm struct {
	purpose kmspb.CryptoKey_CryptoKeyPurpose
	// generate makes key material: an AES or HMAC key, or a PKCS#8 private key.
	generate func() ([]byte, error)
	hash     crypto.Hash // for signing, OAEP and HMAC
	pss      bool        // RSA-PSS rather than PKCS#1 v1.5
	pq       *pqScheme   // post-quantum signing, which takes the data, not a digest
	raw      rawMode     // AES mode of a raw encryption key
	keyLen   int         // bytes of a raw or symmetric key
}

func randomKey(n int) func() ([]byte, error) {
	return func() ([]byte, error) {
		k := make([]byte, n)
		_, err := rand.Read(k)
		return k, err
	}
}

func rsaKey(bits int) func() ([]byte, error) {
	return func() ([]byte, error) {
		k, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			return nil, err
		}
		return x509.MarshalPKCS8PrivateKey(k)
	}
}

func ecKey(c elliptic.Curve) func() ([]byte, error) {
	return func() ([]byte, error) {
		k, err := ecdsa.GenerateKey(c, rand.Reader)
		if err != nil {
			return nil, err
		}
		return x509.MarshalPKCS8PrivateKey(k)
	}
}

func edKey() ([]byte, error) {
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return x509.MarshalPKCS8PrivateKey(k)
}

const (
	encrypt = kmspb.CryptoKey_ENCRYPT_DECRYPT
	sign    = kmspb.CryptoKey_ASYMMETRIC_SIGN
	decrypt = kmspb.CryptoKey_ASYMMETRIC_DECRYPT
	mac     = kmspb.CryptoKey_MAC
	rawEnc  = kmspb.CryptoKey_RAW_ENCRYPT_DECRYPT
)

var algorithms = map[alg]algorithm{
	kmspb.CryptoKeyVersion_GOOGLE_SYMMETRIC_ENCRYPTION: {purpose: encrypt, generate: randomKey(32), keyLen: 32},

	kmspb.CryptoKeyVersion_RSA_SIGN_PSS_2048_SHA256:   {purpose: sign, generate: rsaKey(2048), hash: crypto.SHA256, pss: true},
	kmspb.CryptoKeyVersion_RSA_SIGN_PSS_3072_SHA256:   {purpose: sign, generate: rsaKey(3072), hash: crypto.SHA256, pss: true},
	kmspb.CryptoKeyVersion_RSA_SIGN_PSS_4096_SHA256:   {purpose: sign, generate: rsaKey(4096), hash: crypto.SHA256, pss: true},
	kmspb.CryptoKeyVersion_RSA_SIGN_PSS_4096_SHA512:   {purpose: sign, generate: rsaKey(4096), hash: crypto.SHA512, pss: true},
	kmspb.CryptoKeyVersion_RSA_SIGN_PKCS1_2048_SHA256: {purpose: sign, generate: rsaKey(2048), hash: crypto.SHA256},
	kmspb.CryptoKeyVersion_RSA_SIGN_PKCS1_3072_SHA256: {purpose: sign, generate: rsaKey(3072), hash: crypto.SHA256},
	kmspb.CryptoKeyVersion_RSA_SIGN_PKCS1_4096_SHA256: {purpose: sign, generate: rsaKey(4096), hash: crypto.SHA256},
	kmspb.CryptoKeyVersion_RSA_SIGN_PKCS1_4096_SHA512: {purpose: sign, generate: rsaKey(4096), hash: crypto.SHA512},
	kmspb.CryptoKeyVersion_EC_SIGN_P256_SHA256:        {purpose: sign, generate: ecKey(elliptic.P256()), hash: crypto.SHA256},
	kmspb.CryptoKeyVersion_EC_SIGN_P384_SHA384:        {purpose: sign, generate: ecKey(elliptic.P384()), hash: crypto.SHA384},
	kmspb.CryptoKeyVersion_EC_SIGN_ED25519:            {purpose: sign, generate: edKey},

	kmspb.CryptoKeyVersion_RSA_DECRYPT_OAEP_2048_SHA256: {purpose: decrypt, generate: rsaKey(2048), hash: crypto.SHA256},
	kmspb.CryptoKeyVersion_RSA_DECRYPT_OAEP_3072_SHA256: {purpose: decrypt, generate: rsaKey(3072), hash: crypto.SHA256},
	kmspb.CryptoKeyVersion_RSA_DECRYPT_OAEP_4096_SHA256: {purpose: decrypt, generate: rsaKey(4096), hash: crypto.SHA256},
	kmspb.CryptoKeyVersion_RSA_DECRYPT_OAEP_4096_SHA512: {purpose: decrypt, generate: rsaKey(4096), hash: crypto.SHA512},
	kmspb.CryptoKeyVersion_RSA_DECRYPT_OAEP_2048_SHA1:   {purpose: decrypt, generate: rsaKey(2048), hash: crypto.SHA1},
	kmspb.CryptoKeyVersion_RSA_DECRYPT_OAEP_3072_SHA1:   {purpose: decrypt, generate: rsaKey(3072), hash: crypto.SHA1},
	kmspb.CryptoKeyVersion_RSA_DECRYPT_OAEP_4096_SHA1:   {purpose: decrypt, generate: rsaKey(4096), hash: crypto.SHA1},

	kmspb.CryptoKeyVersion_AES_128_GCM: {purpose: rawEnc, generate: randomKey(16), raw: modeGCM, keyLen: 16},
	kmspb.CryptoKeyVersion_AES_256_GCM: {purpose: rawEnc, generate: randomKey(32), raw: modeGCM, keyLen: 32},
	kmspb.CryptoKeyVersion_AES_128_CBC: {purpose: rawEnc, generate: randomKey(16), raw: modeCBC, keyLen: 16},
	kmspb.CryptoKeyVersion_AES_256_CBC: {purpose: rawEnc, generate: randomKey(32), raw: modeCBC, keyLen: 32},
	kmspb.CryptoKeyVersion_AES_128_CTR: {purpose: rawEnc, generate: randomKey(16), raw: modeCTR, keyLen: 16},
	kmspb.CryptoKeyVersion_AES_256_CTR: {purpose: rawEnc, generate: randomKey(32), raw: modeCTR, keyLen: 32},

	kmspb.CryptoKeyVersion_PQ_SIGN_ML_DSA_44:         {purpose: sign, generate: mldsaScheme(mldsa44.Scheme()).generate, pq: mldsaScheme(mldsa44.Scheme())},
	kmspb.CryptoKeyVersion_PQ_SIGN_ML_DSA_65:         {purpose: sign, generate: mldsaScheme(mldsa65.Scheme()).generate, pq: mldsaScheme(mldsa65.Scheme())},
	kmspb.CryptoKeyVersion_PQ_SIGN_ML_DSA_87:         {purpose: sign, generate: mldsaScheme(mldsa87.Scheme()).generate, pq: mldsaScheme(mldsa87.Scheme())},
	kmspb.CryptoKeyVersion_PQ_SIGN_SLH_DSA_SHA2_128S: {purpose: sign, generate: slhdsaScheme().generate, pq: slhdsaScheme()},

	kmspb.CryptoKeyVersion_HMAC_SHA256: {purpose: mac, generate: randomKey(32), hash: crypto.SHA256},
	kmspb.CryptoKeyVersion_HMAC_SHA1:   {purpose: mac, generate: randomKey(32), hash: crypto.SHA1},
	kmspb.CryptoKeyVersion_HMAC_SHA384: {purpose: mac, generate: randomKey(32), hash: crypto.SHA384},
	kmspb.CryptoKeyVersion_HMAC_SHA512: {purpose: mac, generate: randomKey(32), hash: crypto.SHA512},
	kmspb.CryptoKeyVersion_HMAC_SHA224: {purpose: mac, generate: randomKey(32), hash: crypto.SHA224},
}

// ---- Symmetric encryption ----

// ciphertextMagic starts every ciphertext gcp-local makes, followed by
// the key version number, so Decrypt (given only the key) knows which
// version to use, as Cloud KMS's ciphertexts do.
var ciphertextMagic = []byte("LSK1")

func gcm(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealCiphertext encrypts plaintext with a version's AES key.
func sealCiphertext(key []byte, version uint32, plaintext, aad []byte) ([]byte, error) {
	aead, err := gcm(key)
	if err != nil {
		return nil, err
	}
	out := append([]byte{}, ciphertextMagic...)
	out = binary.BigEndian.AppendUint32(out, version)
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	out = append(out, nonce...)
	return aead.Seal(out, nonce, plaintext, aad), nil
}

var errCiphertext = errors.New("the ciphertext is invalid, or wasn't made with this key")

// ciphertextVersion reads which key version made a ciphertext.
func ciphertextVersion(ct []byte) (uint32, error) {
	if len(ct) < len(ciphertextMagic)+4+12+16 || string(ct[:len(ciphertextMagic)]) != string(ciphertextMagic) {
		return 0, errCiphertext
	}
	return binary.BigEndian.Uint32(ct[len(ciphertextMagic):]), nil
}

// openCiphertext decrypts a ciphertext with its version's AES key.
func openCiphertext(key, ct, aad []byte) ([]byte, error) {
	aead, err := gcm(key)
	if err != nil {
		return nil, err
	}
	rest := ct[len(ciphertextMagic)+4:]
	n := aead.NonceSize()
	plain, err := aead.Open(nil, rest[:n], rest[n:], aad)
	if err != nil {
		return nil, errCiphertext
	}
	return plain, nil
}

// ---- Asymmetric keys ----

func privateKey(material []byte) (crypto.Signer, error) {
	k, err := x509.ParsePKCS8PrivateKey(material)
	if err != nil {
		return nil, err
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("unexpected key type %T", k)
	}
	return s, nil
}

// publicPEM is a version's public key, PEM-encoded as Cloud KMS returns it.
func publicPEM(material []byte) (string, error) {
	k, err := privateKey(material)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKIXPublicKey(k.Public())
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), nil
}

// signDigest signs a digest (or, for Ed25519, the data itself).
func signDigest(a algorithm, material, digest []byte) ([]byte, error) {
	k, err := privateKey(material)
	if err != nil {
		return nil, err
	}
	switch key := k.(type) {
	case ed25519.PrivateKey:
		return ed25519.Sign(key, digest), nil
	case *rsa.PrivateKey:
		if a.pss {
			return rsa.SignPSS(rand.Reader, key, a.hash, digest, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		}
		return rsa.SignPKCS1v15(rand.Reader, key, a.hash, digest)
	case *ecdsa.PrivateKey:
		return ecdsa.SignASN1(rand.Reader, key, digest)
	}
	return nil, fmt.Errorf("can't sign with %T", k)
}

// decryptOAEP decrypts with an RSA decryption key.
func decryptOAEP(a algorithm, material, ciphertext []byte) ([]byte, error) {
	k, err := privateKey(material)
	if err != nil {
		return nil, err
	}
	key, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("can't decrypt with %T", k)
	}
	return rsa.DecryptOAEP(hasher(a.hash), nil, key, ciphertext, nil)
}

func hasher(h crypto.Hash) hash.Hash {
	switch h {
	case crypto.SHA1:
		return sha1.New()
	case crypto.SHA224:
		return sha256.New224()
	case crypto.SHA384:
		return sha512.New384()
	case crypto.SHA512:
		return sha512.New()
	}
	return sha256.New()
}

// macSign is an HMAC of data.
func macSign(a algorithm, key, data []byte) []byte {
	m := hmac.New(func() hash.Hash { return hasher(a.hash) }, key)
	m.Write(data)
	return m.Sum(nil)
}

// crc is the CRC32C checksum Cloud KMS uses for integrity checks.
func crc(data []byte) int64 {
	return int64(crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)))
}
