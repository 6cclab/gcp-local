package kms

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/subtle"
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// maxPlaintext is what Encrypt takes; the Go API below has no limit because
// the services that use it (secret values) do their own envelope encryption
// in AWS.
const maxPlaintext = 4096

func keyUsageErr(r *keyRec, op string) error {
	return kerr("InvalidKeyUsageException", "%s key usage is %s which is not valid for %s.", r.Meta.Arn, r.Meta.KeyUsage, op)
}

// EncryptFor encrypts plaintext under a key of the account and region: for
// services that keep values under a customer key (Secrets Manager, SSM
// SecureString). keyID is a key id, key ARN, alias or alias ARN. The blob
// names its key, so DecryptFor needs no key id.
func (s *Service) EncryptFor(ctx context.Context, account, region, keyID string, plaintext []byte) ([]byte, error) {
	caller := protocol.Caller{Account: account, Region: region}
	action := "kms:GenerateDataKey"
	if call, ok := awslocal.ForwardedCallFrom(ctx); ok && call.Service == "ssm" {
		action = "kms:Encrypt"
	}
	if err := s.checkForwarded(ctx, caller, action, keyID, nil); err != nil {
		return nil, err
	}
	blob, _, err := s.encrypt(ctx, caller, keyID, plaintext, nil, "")
	return blob, err
}

// DecryptFor decrypts a blob EncryptFor made, failing as KMS does when the
// key is disabled or gone.
func (s *Service) DecryptFor(ctx context.Context, account, region, keyID string, blob []byte) ([]byte, error) {
	caller := protocol.Caller{Account: account, Region: region}
	if err := s.checkForwarded(ctx, caller, "kms:Decrypt", keyID, blob); err != nil {
		return nil, err
	}
	plain, _, err := s.decrypt(ctx, caller, keyID, blob, nil, "")
	return plain, err
}

// Ready opens the account's database. A service that calls KMS inside a write
// transaction on the same account database calls it before it begins one:
// opening a second handle on a database while another connection holds its
// write lock can fail with "database is locked".
func (s *Service) Ready(account string) error {
	_, err := s.dbs.For(account)
	return err
}

// CheckKey returns nil when keyID names a key that can be used: it exists
// and is enabled.
func (s *Service) CheckKey(ctx context.Context, account, region, keyID string) error {
	r, _, err := s.lookup(ctx, protocol.Caller{Account: account, Region: region}, keyID)
	if err != nil {
		return err
	}
	return r.usable()
}

// UseKey is CheckKey for a service that uses the key on a caller's behalf
// (Kinesis encrypting records, Firehose creating its grant). Under IAM
// enforcement the caller's policies and the key policy must allow action, like
// "kms:GenerateDataKey", with the call marked by awslocal.WithForwardedCall.
func (s *Service) UseKey(ctx context.Context, account, region, keyID, action string) error {
	if err := s.checkForwarded(ctx, protocol.Caller{Account: account, Region: region}, action, keyID, nil); err != nil {
		return err
	}
	return s.CheckKey(ctx, account, region, keyID)
}

func (s *Service) encrypt(ctx context.Context, c protocol.Caller, ref string, plain []byte, ec map[string]string, alg string) ([]byte, *keyRec, error) {
	r, _, err := s.lookup(ctx, c, ref)
	if err != nil {
		return nil, nil, err
	}
	if err := r.usable(); err != nil {
		return nil, nil, err
	}
	if r.Meta.KeyUsage != usageEncrypt {
		return nil, nil, keyUsageErr(r, "Encrypt")
	}
	material, err := s.material(r)
	if err != nil {
		return nil, nil, err
	}
	if r.Meta.KeySpec == specSymmetric {
		if alg != "" && alg != specSymmetric {
			return nil, nil, kerr("InvalidKeyUsageException", "Algorithm %s is incompatible with key spec %s.", alg, r.Meta.KeySpec)
		}
		blob, err := sealBlob(material, r.Meta.KeyId, plain, ec)
		return blob, r, err
	}
	h, err := oaepHash(alg)
	if err != nil {
		return nil, nil, kerr("InvalidKeyUsageException", "%s", err.Error())
	}
	priv, err := privateKey(material)
	if err != nil {
		return nil, nil, err
	}
	blob, err := rsa.EncryptOAEP(h, rand.Reader, &priv.(*rsa.PrivateKey).PublicKey, plain, nil)
	if err != nil {
		return nil, nil, invalid("The plaintext is too long for %s with %s.", r.Meta.KeySpec, alg)
	}
	return blob, r, nil
}

// decrypt opens a blob. ref may be empty for a symmetric key's blob, which
// names its key.
func (s *Service) decrypt(ctx context.Context, c protocol.Caller, ref string, blob []byte, ec map[string]string, alg string) ([]byte, *keyRec, error) {
	var r *keyRec
	var err error
	if ref != "" {
		if r, _, err = s.lookup(ctx, c, ref); err != nil {
			return nil, nil, err
		}
	}
	if r == nil || r.Meta.KeySpec == specSymmetric {
		id, err := blobKeyID(blob)
		if err != nil {
			return nil, nil, kerr("InvalidCiphertextException", "The ciphertext isn't one aws-local made.")
		}
		if r == nil {
			if r, _, err = s.lookup(ctx, c, id); err != nil {
				return nil, nil, err
			}
		} else if r.Meta.KeyId != id {
			return nil, nil, kerr("IncorrectKeyException", "The key ID in the request does not identify a CMK that can perform this operation.")
		}
	}
	if err := r.usable(); err != nil {
		return nil, nil, err
	}
	if r.Meta.KeyUsage != usageEncrypt {
		return nil, nil, keyUsageErr(r, "Decrypt")
	}
	material, err := s.material(r)
	if err != nil {
		return nil, nil, err
	}
	if r.Meta.KeySpec == specSymmetric {
		plain, err := openBlob(material, blob, ec)
		if err != nil {
			return nil, nil, kerr("InvalidCiphertextException", "The ciphertext is damaged, or the encryption context doesn't match the one it was encrypted with.")
		}
		return plain, r, nil
	}
	h, err := oaepHash(alg)
	if err != nil {
		return nil, nil, kerr("InvalidKeyUsageException", "%s", err.Error())
	}
	priv, err := privateKey(material)
	if err != nil {
		return nil, nil, err
	}
	plain, err := rsa.DecryptOAEP(h, nil, priv.(*rsa.PrivateKey), blob, nil)
	if err != nil {
		return nil, nil, kerr("InvalidCiphertextException", "The ciphertext is damaged or wasn't encrypted with this key and algorithm.")
	}
	return plain, r, nil
}

type encryptIn struct {
	GrantTokens         []string          `json:"GrantTokens"`
	KeyId               string            `json:"KeyId"`
	Plaintext           []byte            `json:"Plaintext"`
	EncryptionContext   map[string]string `json:"EncryptionContext"`
	EncryptionAlgorithm string            `json:"EncryptionAlgorithm"`
}

type encryptOut struct {
	CiphertextBlob      []byte `json:"CiphertextBlob"`
	KeyId               string `json:"KeyId"`
	EncryptionAlgorithm string `json:"EncryptionAlgorithm"`
}

type decryptIn struct {
	GrantTokens         []string          `json:"GrantTokens"`
	CiphertextBlob      []byte            `json:"CiphertextBlob"`
	EncryptionContext   map[string]string `json:"EncryptionContext"`
	KeyId               string            `json:"KeyId"`
	EncryptionAlgorithm string            `json:"EncryptionAlgorithm"`
}

type decryptOut struct {
	KeyId               string `json:"KeyId"`
	Plaintext           []byte `json:"Plaintext"`
	EncryptionAlgorithm string `json:"EncryptionAlgorithm"`
}

func algOrDefault(r *keyRec, alg string) string {
	if alg == "" && r.Meta.KeySpec == specSymmetric {
		return specSymmetric
	}
	return alg
}

type dataKeyIn struct {
	GrantTokens       []string          `json:"GrantTokens"`
	KeyId             string            `json:"KeyId"`
	EncryptionContext map[string]string `json:"EncryptionContext"`
	NumberOfBytes     int               `json:"NumberOfBytes"`
	KeySpec           string            `json:"KeySpec"`
}

type dataKeyOut struct {
	CiphertextBlob []byte `json:"CiphertextBlob"`
	Plaintext      []byte `json:"Plaintext,omitempty"`
	KeyId          string `json:"KeyId"`
}

type dataKeyPairIn struct {
	GrantTokens       []string          `json:"GrantTokens"`
	KeyId             string            `json:"KeyId"`
	EncryptionContext map[string]string `json:"EncryptionContext"`
	KeyPairSpec       string            `json:"KeyPairSpec"`
}

type dataKeyPairOut struct {
	PrivateKeyCiphertextBlob []byte `json:"PrivateKeyCiphertextBlob"`
	PrivateKeyPlaintext      []byte `json:"PrivateKeyPlaintext,omitempty"`
	PublicKey                []byte `json:"PublicKey"`
	KeyId                    string `json:"KeyId"`
	KeyPairSpec              string `json:"KeyPairSpec"`
}

func dataKeyLength(in *dataKeyIn) (int, error) {
	switch {
	case in.NumberOfBytes != 0 && in.KeySpec != "":
		return 0, invalid("Specify either KeySpec or NumberOfBytes, not both.")
	case in.KeySpec == "AES_256":
		return 32, nil
	case in.KeySpec == "AES_128":
		return 16, nil
	case in.KeySpec != "":
		return 0, invalid("Value '%s' at 'keySpec' failed to satisfy constraint: Member must satisfy enum value set: [AES_256, AES_128]", in.KeySpec)
	case in.NumberOfBytes < 1 || in.NumberOfBytes > 1024:
		return 0, invalid("Specify KeySpec, or NumberOfBytes between 1 and 1024.")
	}
	return in.NumberOfBytes, nil
}

func (s *Service) dataKey(withPlaintext bool) func(context.Context, *dataKeyIn) (*dataKeyOut, error) {
	return func(ctx context.Context, in *dataKeyIn) (*dataKeyOut, error) {
		n, err := dataKeyLength(in)
		if err != nil {
			return nil, err
		}
		plain := randomBytes(n)
		blob, r, err := s.encrypt(ctx, protocol.CallerFrom(ctx), in.KeyId, plain, in.EncryptionContext, "")
		if err != nil {
			return nil, err
		}
		if r.Meta.KeySpec != specSymmetric {
			return nil, keyUsageErr(r, "GenerateDataKey")
		}
		out := &dataKeyOut{CiphertextBlob: blob, KeyId: r.Meta.Arn}
		if withPlaintext {
			out.Plaintext = plain
		}
		return out, nil
	}
}

func (s *Service) dataKeyPair(withPlaintext bool) func(context.Context, *dataKeyPairIn) (*dataKeyPairOut, error) {
	return func(ctx context.Context, in *dataKeyPairIn) (*dataKeyPairOut, error) {
		if !isAsymmetric(in.KeyPairSpec) {
			return nil, invalid("Value '%s' at 'keyPairSpec' failed to satisfy constraint: Member must be an RSA_* or ECC_* key spec.", in.KeyPairSpec)
		}
		priv, err := newMaterial(in.KeyPairSpec)
		if err != nil {
			return nil, err
		}
		pub, err := publicKeyDER(priv)
		if err != nil {
			return nil, err
		}
		blob, r, err := s.encrypt(ctx, protocol.CallerFrom(ctx), in.KeyId, priv, in.EncryptionContext, "")
		if err != nil {
			return nil, err
		}
		if r.Meta.KeySpec != specSymmetric {
			return nil, keyUsageErr(r, "GenerateDataKeyPair")
		}
		out := &dataKeyPairOut{PrivateKeyCiphertextBlob: blob, PublicKey: pub, KeyId: r.Meta.Arn, KeyPairSpec: in.KeyPairSpec}
		if withPlaintext {
			out.PrivateKeyPlaintext = priv
		}
		return out, nil
	}
}

type signIn struct {
	GrantTokens      []string `json:"GrantTokens"`
	KeyId            string   `json:"KeyId"`
	Message          []byte   `json:"Message"`
	MessageType      string   `json:"MessageType"`
	SigningAlgorithm string   `json:"SigningAlgorithm"`
}

type signOut struct {
	KeyId            string `json:"KeyId"`
	Signature        []byte `json:"Signature"`
	SigningAlgorithm string `json:"SigningAlgorithm"`
}

type verifyIn struct {
	signIn
	Signature []byte `json:"Signature"`
}

type verifyOut struct {
	KeyId            string `json:"KeyId"`
	SignatureValid   bool   `json:"SignatureValid"`
	SigningAlgorithm string `json:"SigningAlgorithm"`
}

// signingKey finds a key that can sign with alg and computes the digest.
func (s *Service) signingKey(ctx context.Context, in *signIn, op string) (*keyRec, []byte, error) {
	if len(in.Message) == 0 {
		return nil, nil, invalid("Message must be at least 1 byte.")
	}
	if in.MessageType != "" && in.MessageType != "RAW" && in.MessageType != "DIGEST" {
		return nil, nil, invalid("Value '%s' at 'messageType' failed to satisfy constraint: Member must satisfy enum value set: [RAW, DIGEST]", in.MessageType)
	}
	if in.MessageType != "DIGEST" && len(in.Message) > 4096 {
		return nil, nil, invalid("A RAW message can be at most 4096 bytes; sign its digest with MessageType DIGEST.")
	}
	r, _, err := s.lookup(ctx, protocol.CallerFrom(ctx), in.KeyId)
	if err != nil {
		return nil, nil, err
	}
	if err := r.usable(); err != nil {
		return nil, nil, err
	}
	if r.Meta.KeyUsage != usageSign {
		return nil, nil, keyUsageErr(r, op)
	}
	if !slices.Contains(r.Meta.SigningAlgorithms, in.SigningAlgorithm) {
		return nil, nil, kerr("InvalidKeyUsageException", "Algorithm %s is incompatible with key spec %s.", in.SigningAlgorithm, r.Meta.KeySpec)
	}
	digest, _, err := digestOf(in.SigningAlgorithm, in.MessageType, in.Message)
	if err != nil {
		return nil, nil, invalid("%s", err.Error())
	}
	return r, digest, nil
}

type macIn struct {
	GrantTokens  []string `json:"GrantTokens"`
	KeyId        string   `json:"KeyId"`
	Message      []byte   `json:"Message"`
	MacAlgorithm string   `json:"MacAlgorithm"`
}

type macOut struct {
	Mac          []byte `json:"Mac"`
	MacAlgorithm string `json:"MacAlgorithm"`
	KeyId        string `json:"KeyId"`
}

func (s *Service) macKey(ctx context.Context, in *macIn) (*keyRec, []byte, error) {
	if len(in.Message) == 0 || len(in.Message) > 4096 {
		return nil, nil, invalid("Message must be 1 to 4096 bytes.")
	}
	r, _, err := s.lookup(ctx, protocol.CallerFrom(ctx), in.KeyId)
	if err != nil {
		return nil, nil, err
	}
	if err := r.usable(); err != nil {
		return nil, nil, err
	}
	if r.Meta.KeyUsage != usageMAC {
		return nil, nil, keyUsageErr(r, "GenerateMac")
	}
	if !slices.Contains(r.Meta.MacAlgorithms, in.MacAlgorithm) {
		return nil, nil, kerr("InvalidKeyUsageException", "Algorithm %s is incompatible with key spec %s.", in.MacAlgorithm, r.Meta.KeySpec)
	}
	key, err := s.material(r)
	if err != nil {
		return nil, nil, err
	}
	mac, err := macOf(in.MacAlgorithm, key, in.Message)
	return r, mac, err
}

func (s *Service) registerCrypto() {
	t := s.table
	protocol.Register(t, "Encrypt", func(ctx context.Context, in *encryptIn) (*encryptOut, error) {
		if len(in.Plaintext) == 0 || len(in.Plaintext) > maxPlaintext {
			return nil, invalid("Plaintext must be 1 to %d bytes.", maxPlaintext)
		}
		blob, r, err := s.encrypt(ctx, protocol.CallerFrom(ctx), in.KeyId, in.Plaintext, in.EncryptionContext, in.EncryptionAlgorithm)
		if err != nil {
			return nil, err
		}
		return &encryptOut{CiphertextBlob: blob, KeyId: r.Meta.Arn, EncryptionAlgorithm: algOrDefault(r, in.EncryptionAlgorithm)}, nil
	})
	protocol.Register(t, "Decrypt", func(ctx context.Context, in *decryptIn) (*decryptOut, error) {
		plain, r, err := s.decrypt(ctx, protocol.CallerFrom(ctx), in.KeyId, in.CiphertextBlob, in.EncryptionContext, in.EncryptionAlgorithm)
		if err != nil {
			return nil, err
		}
		return &decryptOut{KeyId: r.Meta.Arn, Plaintext: plain, EncryptionAlgorithm: algOrDefault(r, in.EncryptionAlgorithm)}, nil
	})
	protocol.Register(t, "ReEncrypt", func(ctx context.Context, in *struct {
		GrantTokens                    []string          `json:"GrantTokens"`
		CiphertextBlob                 []byte            `json:"CiphertextBlob"`
		SourceEncryptionContext        map[string]string `json:"SourceEncryptionContext"`
		SourceKeyId                    string            `json:"SourceKeyId"`
		DestinationKeyId               string            `json:"DestinationKeyId"`
		DestinationEncryptionContext   map[string]string `json:"DestinationEncryptionContext"`
		SourceEncryptionAlgorithm      string            `json:"SourceEncryptionAlgorithm"`
		DestinationEncryptionAlgorithm string            `json:"DestinationEncryptionAlgorithm"`
	}) (*struct {
		CiphertextBlob                 []byte `json:"CiphertextBlob"`
		SourceKeyId                    string `json:"SourceKeyId"`
		KeyId                          string `json:"KeyId"`
		SourceEncryptionAlgorithm      string `json:"SourceEncryptionAlgorithm"`
		DestinationEncryptionAlgorithm string `json:"DestinationEncryptionAlgorithm"`
	}, error) {
		c := protocol.CallerFrom(ctx)
		plain, src, err := s.decrypt(ctx, c, in.SourceKeyId, in.CiphertextBlob, in.SourceEncryptionContext, in.SourceEncryptionAlgorithm)
		if err != nil {
			return nil, err
		}
		blob, dst, err := s.encrypt(ctx, c, in.DestinationKeyId, plain, in.DestinationEncryptionContext, in.DestinationEncryptionAlgorithm)
		if err != nil {
			return nil, err
		}
		return &struct {
			CiphertextBlob                 []byte `json:"CiphertextBlob"`
			SourceKeyId                    string `json:"SourceKeyId"`
			KeyId                          string `json:"KeyId"`
			SourceEncryptionAlgorithm      string `json:"SourceEncryptionAlgorithm"`
			DestinationEncryptionAlgorithm string `json:"DestinationEncryptionAlgorithm"`
		}{blob, src.Meta.Arn, dst.Meta.Arn, algOrDefault(src, in.SourceEncryptionAlgorithm), algOrDefault(dst, in.DestinationEncryptionAlgorithm)}, nil
	})
	protocol.Register(t, "GenerateDataKey", s.dataKey(true))
	protocol.Register(t, "GenerateDataKeyWithoutPlaintext", s.dataKey(false))
	protocol.Register(t, "GenerateDataKeyPair", s.dataKeyPair(true))
	protocol.Register(t, "GenerateDataKeyPairWithoutPlaintext", s.dataKeyPair(false))
	protocol.Register(t, "GenerateRandom", func(_ context.Context, in *struct {
		NumberOfBytes int `json:"NumberOfBytes"`
	}) (*struct {
		Plaintext []byte `json:"Plaintext"`
	}, error) {
		if in.NumberOfBytes < 1 || in.NumberOfBytes > 1024 {
			return nil, invalid("NumberOfBytes must be between 1 and 1024.")
		}
		return &struct {
			Plaintext []byte `json:"Plaintext"`
		}{randomBytes(in.NumberOfBytes)}, nil
	})
	protocol.Register(t, "Sign", func(ctx context.Context, in *signIn) (*signOut, error) {
		r, digest, err := s.signingKey(ctx, in, "Sign")
		if err != nil {
			return nil, err
		}
		material, err := s.material(r)
		if err != nil {
			return nil, err
		}
		priv, err := privateKey(material)
		if err != nil {
			return nil, err
		}
		h, _, _ := hashOf(in.SigningAlgorithm)
		sig, err := signDigest(priv, in.SigningAlgorithm, h, digest)
		if err != nil {
			return nil, err
		}
		return &signOut{KeyId: r.Meta.Arn, Signature: sig, SigningAlgorithm: in.SigningAlgorithm}, nil
	})
	protocol.Register(t, "Verify", func(ctx context.Context, in *verifyIn) (*verifyOut, error) {
		r, digest, err := s.signingKey(ctx, &in.signIn, "Verify")
		if err != nil {
			return nil, err
		}
		material, err := s.material(r)
		if err != nil {
			return nil, err
		}
		priv, err := privateKey(material)
		if err != nil {
			return nil, err
		}
		h, _, _ := hashOf(in.SigningAlgorithm)
		if !verifyDigest(priv.Public(), in.SigningAlgorithm, h, digest, in.Signature) {
			return nil, kerr("KMSInvalidSignatureException", "The signature is not valid for the message and key.")
		}
		return &verifyOut{KeyId: r.Meta.Arn, SignatureValid: true, SigningAlgorithm: in.SigningAlgorithm}, nil
	})
	protocol.Register(t, "GetPublicKey", func(ctx context.Context, in *keyIDIn) (*struct {
		KeyId                 string   `json:"KeyId"`
		PublicKey             []byte   `json:"PublicKey"`
		CustomerMasterKeySpec string   `json:"CustomerMasterKeySpec"`
		KeySpec               string   `json:"KeySpec"`
		KeyUsage              string   `json:"KeyUsage"`
		EncryptionAlgorithms  []string `json:"EncryptionAlgorithms,omitempty"`
		SigningAlgorithms     []string `json:"SigningAlgorithms,omitempty"`
	}, error) {
		r, _, err := s.lookup(ctx, protocol.CallerFrom(ctx), in.KeyId)
		if err != nil {
			return nil, err
		}
		if err := r.usable(); err != nil {
			return nil, err
		}
		if !isAsymmetric(r.Meta.KeySpec) {
			return nil, kerr("UnsupportedOperationException", "%s is not an asymmetric key.", r.Meta.Arn)
		}
		material, err := s.material(r)
		if err != nil {
			return nil, err
		}
		pub, err := publicKeyDER(material)
		if err != nil {
			return nil, err
		}
		return &struct {
			KeyId                 string   `json:"KeyId"`
			PublicKey             []byte   `json:"PublicKey"`
			CustomerMasterKeySpec string   `json:"CustomerMasterKeySpec"`
			KeySpec               string   `json:"KeySpec"`
			KeyUsage              string   `json:"KeyUsage"`
			EncryptionAlgorithms  []string `json:"EncryptionAlgorithms,omitempty"`
			SigningAlgorithms     []string `json:"SigningAlgorithms,omitempty"`
		}{r.Meta.Arn, pub, r.Meta.KeySpec, r.Meta.KeySpec, r.Meta.KeyUsage, r.Meta.EncryptionAlgorithms, r.Meta.SigningAlgorithms}, nil
	})
	protocol.Register(t, "GenerateMac", func(ctx context.Context, in *macIn) (*macOut, error) {
		r, mac, err := s.macKey(ctx, in)
		if err != nil {
			return nil, err
		}
		return &macOut{Mac: mac, MacAlgorithm: in.MacAlgorithm, KeyId: r.Meta.Arn}, nil
	})
	protocol.Register(t, "VerifyMac", func(ctx context.Context, in *struct {
		macIn
		Mac []byte `json:"Mac"`
	}) (*struct {
		KeyId        string `json:"KeyId"`
		MacValid     bool   `json:"MacValid"`
		MacAlgorithm string `json:"MacAlgorithm"`
	}, error) {
		r, mac, err := s.macKey(ctx, &in.macIn)
		if err != nil {
			return nil, err
		}
		if subtle.ConstantTimeCompare(mac, in.Mac) != 1 {
			return nil, kerr("KMSInvalidMacException", "The MAC is not valid for the message and key.")
		}
		return &struct {
			KeyId        string `json:"KeyId"`
			MacValid     bool   `json:"MacValid"`
			MacAlgorithm string `json:"MacAlgorithm"`
		}{r.Meta.Arn, true, in.MacAlgorithm}, nil
	})
}
