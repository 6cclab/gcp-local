package kms

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"errors"
	"fmt"
	"hash"
	"sort"
	"strings"
)

// Key specs and usages, as the API names them.
const (
	specSymmetric = "SYMMETRIC_DEFAULT"

	usageEncrypt = "ENCRYPT_DECRYPT"
	usageSign    = "SIGN_VERIFY"
	usageMAC     = "GENERATE_VERIFY_MAC"
)

var keySpecs = []string{specSymmetric, "RSA_2048", "RSA_3072", "RSA_4096",
	"ECC_NIST_P256", "ECC_NIST_P384", "ECC_NIST_P521", "HMAC_224", "HMAC_256", "HMAC_384", "HMAC_512"}

// specUsages are the key usages each kind of spec allows; the first is the
// default when the request names none.
func specUsages(spec string) []string {
	switch {
	case spec == specSymmetric:
		return []string{usageEncrypt}
	case strings.HasPrefix(spec, "RSA_"):
		return []string{usageEncrypt, usageSign}
	case strings.HasPrefix(spec, "ECC_"):
		return []string{usageSign}
	case strings.HasPrefix(spec, "HMAC_"):
		return []string{usageMAC}
	}
	return nil
}

func isAsymmetric(spec string) bool {
	return strings.HasPrefix(spec, "RSA_") || strings.HasPrefix(spec, "ECC_")
}

// Algorithms a key advertises and accepts.
func encryptionAlgorithms(spec, usage string) []string {
	switch {
	case spec == specSymmetric:
		return []string{specSymmetric}
	case strings.HasPrefix(spec, "RSA_") && usage == usageEncrypt:
		return []string{"RSAES_OAEP_SHA_1", "RSAES_OAEP_SHA_256"}
	}
	return nil
}

func signingAlgorithms(spec, usage string) []string {
	if usage != usageSign {
		return nil
	}
	switch spec {
	case "ECC_NIST_P256":
		return []string{"ECDSA_SHA_256"}
	case "ECC_NIST_P384":
		return []string{"ECDSA_SHA_384"}
	case "ECC_NIST_P521":
		return []string{"ECDSA_SHA_512"}
	}
	if strings.HasPrefix(spec, "RSA_") {
		return []string{"RSASSA_PKCS1_V1_5_SHA_256", "RSASSA_PKCS1_V1_5_SHA_384", "RSASSA_PKCS1_V1_5_SHA_512",
			"RSASSA_PSS_SHA_256", "RSASSA_PSS_SHA_384", "RSASSA_PSS_SHA_512"}
	}
	return nil
}

func macAlgorithms(spec string) []string {
	if strings.HasPrefix(spec, "HMAC_") {
		return []string{"HMAC_SHA_" + strings.TrimPrefix(spec, "HMAC_")}
	}
	return nil
}

// newMaterial makes the key material for a spec: 32 random bytes for AES,
// the HMAC key, or a PKCS #8 private key.
func newMaterial(spec string) ([]byte, error) {
	switch spec {
	case specSymmetric:
		return randomBytes(32), nil
	case "HMAC_224", "HMAC_256", "HMAC_384", "HMAC_512":
		return randomBytes(map[string]int{"HMAC_224": 28, "HMAC_256": 32, "HMAC_384": 48, "HMAC_512": 64}[spec]), nil
	case "RSA_2048", "RSA_3072", "RSA_4096":
		var bits int
		fmt.Sscanf(spec, "RSA_%d", &bits)
		k, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			return nil, err
		}
		return x509.MarshalPKCS8PrivateKey(k)
	case "ECC_NIST_P256", "ECC_NIST_P384", "ECC_NIST_P521":
		k, err := ecdsa.GenerateKey(curveOf(spec), rand.Reader)
		if err != nil {
			return nil, err
		}
		return x509.MarshalPKCS8PrivateKey(k)
	}
	return nil, fmt.Errorf("unknown key spec %q", spec)
}

func curveOf(spec string) elliptic.Curve {
	switch spec {
	case "ECC_NIST_P384":
		return elliptic.P384()
	case "ECC_NIST_P521":
		return elliptic.P521()
	}
	return elliptic.P256()
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func privateKey(der []byte) (crypto.Signer, error) {
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, errors.New("key material isn't an asymmetric key")
	}
	return s, nil
}

// publicKeyDER is the SubjectPublicKeyInfo GetPublicKey returns.
func publicKeyDER(privDER []byte) ([]byte, error) {
	k, err := privateKey(privDER)
	if err != nil {
		return nil, err
	}
	return x509.MarshalPKIXPublicKey(k.Public())
}

// The ciphertext blob of a symmetric key: version byte, the key id's length
// and bytes, the GCM nonce, then the sealed data. The key id is in it so
// Decrypt works without a KeyId, as with AWS.
const blobVersion = 1

// encryptContext is the canonical form of an encryption context: sorted
// "key\x00value\x00" pairs, bound in as AAD.
func encryptContext(ec map[string]string) []byte {
	keys := make([]string, 0, len(ec))
	for k := range ec {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b []byte
	for _, k := range keys {
		b = append(b, k...)
		b = append(b, 0)
		b = append(b, ec[k]...)
		b = append(b, 0)
	}
	return b
}

func gcm(material []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(material)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func aad(keyID string, ec map[string]string) []byte {
	return append([]byte(keyID+"\x00"), encryptContext(ec)...)
}

func sealBlob(material []byte, keyID string, plain []byte, ec map[string]string) ([]byte, error) {
	aead, err := gcm(material)
	if err != nil {
		return nil, err
	}
	nonce := randomBytes(aead.NonceSize())
	blob := append([]byte{blobVersion, byte(len(keyID))}, keyID...)
	blob = append(blob, nonce...)
	return aead.Seal(blob, nonce, plain, aad(keyID, ec)), nil
}

var errInvalidCiphertext = errors.New("invalid ciphertext")

// blobKeyID reads the key id out of a ciphertext blob.
func blobKeyID(blob []byte) (string, error) {
	if len(blob) < 2 || blob[0] != blobVersion || len(blob) < 2+int(blob[1]) {
		return "", errInvalidCiphertext
	}
	return string(blob[2 : 2+int(blob[1])]), nil
}

func openBlob(material []byte, blob []byte, ec map[string]string) ([]byte, error) {
	keyID, err := blobKeyID(blob)
	if err != nil {
		return nil, err
	}
	aead, err := gcm(material)
	if err != nil {
		return nil, err
	}
	rest := blob[2+len(keyID):]
	if len(rest) < aead.NonceSize() {
		return nil, errInvalidCiphertext
	}
	plain, err := aead.Open(nil, rest[:aead.NonceSize()], rest[aead.NonceSize():], aad(keyID, ec))
	if err != nil {
		return nil, errInvalidCiphertext
	}
	return plain, nil
}

// hashOf is the digest an algorithm name ends with.
func hashOf(alg string) (crypto.Hash, func() hash.Hash, error) {
	switch {
	case strings.HasSuffix(alg, "SHA_1"):
		return crypto.SHA1, sha1.New, nil
	case strings.HasSuffix(alg, "SHA_224"):
		return crypto.SHA224, sha256.New224, nil
	case strings.HasSuffix(alg, "SHA_256"):
		return crypto.SHA256, sha256.New, nil
	case strings.HasSuffix(alg, "SHA_384"):
		return crypto.SHA384, sha512.New384, nil
	case strings.HasSuffix(alg, "SHA_512"):
		return crypto.SHA512, sha512.New, nil
	}
	return 0, nil, fmt.Errorf("%q isn't a signing algorithm", alg)
}

// digestOf returns the digest to sign: msg itself for MessageType DIGEST
// (which must be as long as the hash), else its hash.
func digestOf(alg, messageType string, msg []byte) ([]byte, crypto.Hash, error) {
	h, newHash, err := hashOf(alg)
	if err != nil {
		return nil, 0, err
	}
	if messageType == "DIGEST" {
		if len(msg) != h.Size() {
			return nil, 0, fmt.Errorf("the digest is %d bytes, but %s needs %d", len(msg), alg, h.Size())
		}
		return msg, h, nil
	}
	w := newHash()
	w.Write(msg)
	return w.Sum(nil), h, nil
}

func signDigest(priv crypto.Signer, alg string, h crypto.Hash, digest []byte) ([]byte, error) {
	if strings.HasPrefix(alg, "RSASSA_PSS") {
		return priv.Sign(rand.Reader, digest, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: h})
	}
	return priv.Sign(rand.Reader, digest, h)
}

func verifyDigest(pub crypto.PublicKey, alg string, h crypto.Hash, digest, sig []byte) bool {
	switch k := pub.(type) {
	case *rsa.PublicKey:
		if strings.HasPrefix(alg, "RSASSA_PSS") {
			return rsa.VerifyPSS(k, h, digest, sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) == nil
		}
		return rsa.VerifyPKCS1v15(k, h, digest, sig) == nil
	case *ecdsa.PublicKey:
		return ecdsa.VerifyASN1(k, digest, sig)
	}
	return false
}

func macOf(alg string, key, msg []byte) ([]byte, error) {
	_, newHash, err := hashOf(alg)
	if err != nil {
		return nil, err
	}
	m := hmac.New(newHash, key)
	m.Write(msg)
	return m.Sum(nil), nil
}

func oaepHash(alg string) (hash.Hash, error) {
	switch alg {
	case "RSAES_OAEP_SHA_1":
		return sha1.New(), nil
	case "RSAES_OAEP_SHA_256":
		return sha256.New(), nil
	}
	return nil, fmt.Errorf("%q isn't an encryption algorithm for an RSA key", alg)
}
