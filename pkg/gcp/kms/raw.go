package kms

// Raw encryption: RawEncrypt and RawDecrypt with AES-GCM, AES-CBC and
// AES-CTR keys (purpose RAW_ENCRYPT_DECRYPT). Unlike Encrypt, the ciphertext
// is the bare AES output, so another AES implementation can decrypt it given
// the key's IV: gcp-local doesn't wrap it in its own envelope.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type rawMode int

const (
	modeNone rawMode = iota
	modeGCM
	modeCBC
	modeCTR
)

const (
	gcmIVSize        = 12
	defaultGCMTagLen = 16
)

// rawParams checks the IV, tag length and AAD a raw operation was given for a
// mode, and returns the tag length that applies and the IV (made when
// generate is set and none was given).
func rawParams(mode rawMode, iv []byte, tagLen int32, aad []byte, generate bool) ([]byte, int, error) {
	ivSize := aes.BlockSize
	if mode == modeGCM {
		ivSize = gcmIVSize
	}
	if len(iv) == 0 && generate {
		iv = make([]byte, ivSize)
		rand.Read(iv)
	}
	if len(iv) != ivSize {
		return nil, 0, status.Errorf(codes.InvalidArgument, "The initialization vector is %d bytes: this algorithm needs %d.", len(iv), ivSize)
	}
	if mode != modeGCM {
		if tagLen != 0 {
			return nil, 0, status.Error(codes.InvalidArgument, "tag_length applies to AES-GCM keys only.")
		}
		if len(aad) > 0 {
			return nil, 0, status.Error(codes.InvalidArgument, "additional_authenticated_data applies to AES-GCM keys only.")
		}
		return iv, 0, nil
	}
	if tagLen == 0 {
		tagLen = defaultGCMTagLen
	}
	if tagLen < 12 || tagLen > 16 {
		return nil, 0, status.Errorf(codes.InvalidArgument, "tag_length is %d: use 12 to 16 for AES-GCM.", tagLen)
	}
	return iv, int(tagLen), nil
}

func rawSeal(mode rawMode, key, iv, plaintext, aad []byte, tagLen int) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	switch mode {
	case modeGCM:
		g, err := cipher.NewGCMWithTagSize(block, tagLen)
		if err != nil {
			return nil, err
		}
		return g.Seal(nil, iv, plaintext, aad), nil
	case modeCBC:
		if len(plaintext)%aes.BlockSize != 0 {
			return nil, status.Errorf(codes.InvalidArgument, "AES-CBC doesn't pad: the plaintext is %d bytes, which isn't a multiple of %d.", len(plaintext), aes.BlockSize)
		}
		out := make([]byte, len(plaintext))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, plaintext)
		return out, nil
	default:
		out := make([]byte, len(plaintext))
		cipher.NewCTR(block, iv).XORKeyStream(out, plaintext)
		return out, nil
	}
}

var errRawDecrypt = errors.New("the ciphertext, initialization vector or additional data doesn't match this key")

func rawOpen(mode rawMode, key, iv, ciphertext, aad []byte, tagLen int) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	switch mode {
	case modeGCM:
		g, err := cipher.NewGCMWithTagSize(block, tagLen)
		if err != nil {
			return nil, err
		}
		plain, err := g.Open(nil, iv, ciphertext, aad)
		if err != nil {
			return nil, errRawDecrypt
		}
		return plain, nil
	case modeCBC:
		if len(ciphertext)%aes.BlockSize != 0 {
			return nil, status.Errorf(codes.InvalidArgument, "The ciphertext is %d bytes, which isn't a multiple of %d.", len(ciphertext), aes.BlockSize)
		}
		out := make([]byte, len(ciphertext))
		cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, ciphertext)
		return out, nil
	default:
		out := make([]byte, len(ciphertext))
		cipher.NewCTR(block, iv).XORKeyStream(out, ciphertext)
		return out, nil
	}
}

func (s *Service) RawEncrypt(_ context.Context, r *kmspb.RawEncryptRequest) (*kmspb.RawEncryptResponse, error) {
	if len(r.GetPlaintext()) > maxData || len(r.GetAdditionalAuthenticatedData()) > maxData {
		return nil, status.Error(codes.InvalidArgument, "The plaintext and additional data can be at most 64 KiB each.")
	}
	okP, err := checkCRC(r.GetPlaintext(), r.GetPlaintextCrc32C(), "plaintext")
	if err != nil {
		return nil, err
	}
	okA, err := checkCRC(r.GetAdditionalAuthenticatedData(), r.GetAdditionalAuthenticatedDataCrc32C(), "additional data")
	if err != nil {
		return nil, err
	}
	okIV, err := checkCRC(r.GetInitializationVector(), r.GetInitializationVectorCrc32C(), "initialization vector")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, k, ver, _, err := s.versionFor(r.GetName())
	if err != nil {
		return nil, err
	}
	if err := usable(k, ver, rawEnc); err != nil {
		return nil, err
	}
	a := algorithms[ver.v.Algorithm]
	iv, tagLen, err := rawParams(a.raw, r.GetInitializationVector(), 0, r.GetAdditionalAuthenticatedData(), true)
	if err != nil {
		return nil, err
	}
	ct, err := rawSeal(a.raw, ver.material, iv, r.GetPlaintext(), r.GetAdditionalAuthenticatedData(), tagLen)
	if err != nil {
		return nil, err
	}
	return &kmspb.RawEncryptResponse{Name: ver.v.Name, Ciphertext: ct, CiphertextCrc32C: wrapperspb.Int64(crc(ct)),
		InitializationVector: iv, InitializationVectorCrc32C: wrapperspb.Int64(crc(iv)), TagLength: int32(tagLen),
		VerifiedPlaintextCrc32C: okP, VerifiedAdditionalAuthenticatedDataCrc32C: okA, VerifiedInitializationVectorCrc32C: okIV,
		ProtectionLevel: ver.v.ProtectionLevel}, nil
}

func (s *Service) RawDecrypt(_ context.Context, r *kmspb.RawDecryptRequest) (*kmspb.RawDecryptResponse, error) {
	okC, err := checkCRC(r.GetCiphertext(), r.GetCiphertextCrc32C(), "ciphertext")
	if err != nil {
		return nil, err
	}
	okA, err := checkCRC(r.GetAdditionalAuthenticatedData(), r.GetAdditionalAuthenticatedDataCrc32C(), "additional data")
	if err != nil {
		return nil, err
	}
	okIV, err := checkCRC(r.GetInitializationVector(), r.GetInitializationVectorCrc32C(), "initialization vector")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, k, ver, _, err := s.versionFor(r.GetName())
	if err != nil {
		return nil, err
	}
	if err := usable(k, ver, rawEnc); err != nil {
		return nil, err
	}
	a := algorithms[ver.v.Algorithm]
	iv, tagLen, err := rawParams(a.raw, r.GetInitializationVector(), r.GetTagLength(), r.GetAdditionalAuthenticatedData(), false)
	if err != nil {
		return nil, err
	}
	plain, err := rawOpen(a.raw, ver.material, iv, r.GetCiphertext(), r.GetAdditionalAuthenticatedData(), tagLen)
	if err != nil {
		if status.Code(err) != codes.Unknown {
			return nil, err
		}
		return nil, status.Error(codes.InvalidArgument, "Decryption failed: "+err.Error()+".")
	}
	return &kmspb.RawDecryptResponse{Plaintext: plain, PlaintextCrc32C: wrapperspb.Int64(crc(plain)), ProtectionLevel: ver.v.ProtectionLevel,
		VerifiedCiphertextCrc32C: okC, VerifiedAdditionalAuthenticatedDataCrc32C: okA, VerifiedInitializationVectorCrc32C: okIV}, nil
}
