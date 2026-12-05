package kms

// Post-quantum signatures: ML-DSA (FIPS 204) and SLH-DSA (FIPS 205), from
// Cloudflare's CIRCL library (BSD-3-Clause). These sign the data itself, as
// Cloud KMS's PQ_SIGN_* algorithms do, with an empty context, and their
// public keys are the raw NIST encodings (PublicKey.public_key), not PEM.

import (
	"crypto/rand"
	"fmt"

	circlsign "github.com/cloudflare/circl/sign"
	"github.com/cloudflare/circl/sign/slhdsa"
)

type pqScheme struct {
	// generate makes a private key, as bytes.
	generate func() ([]byte, error)
	// sign signs data with a private key.
	sign func(material, data []byte) ([]byte, error)
	// public is the private key's public half, as bytes.
	public func(material []byte) ([]byte, error)
	// verify checks a signature; tests use it.
	verify func(public, data, sig []byte) bool
}

func mldsaScheme(s circlsign.Scheme) *pqScheme {
	return &pqScheme{
		generate: func() ([]byte, error) {
			_, sk, err := s.GenerateKey()
			if err != nil {
				return nil, err
			}
			return sk.MarshalBinary()
		},
		sign: func(material, data []byte) (sig []byte, err error) {
			sk, err := s.UnmarshalBinaryPrivateKey(material)
			if err != nil {
				return nil, err
			}
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("signing failed: %v", r)
				}
			}()
			return s.Sign(sk, data, nil), nil
		},
		public: func(material []byte) ([]byte, error) {
			sk, err := s.UnmarshalBinaryPrivateKey(material)
			if err != nil {
				return nil, err
			}
			return sk.Public().(circlsign.PublicKey).MarshalBinary()
		},
		verify: func(public, data, sig []byte) bool {
			pk, err := s.UnmarshalBinaryPublicKey(public)
			return err == nil && s.Verify(pk, data, sig, nil)
		},
	}
}

func slhdsaScheme() *pqScheme {
	const id = slhdsa.SHA2_128s
	load := func(material []byte) (*slhdsa.PrivateKey, error) {
		k := &slhdsa.PrivateKey{ID: id}
		if err := k.UnmarshalBinary(material); err != nil {
			return nil, err
		}
		return k, nil
	}
	return &pqScheme{
		generate: func() ([]byte, error) {
			_, sk, err := slhdsa.GenerateKey(rand.Reader, id)
			if err != nil {
				return nil, err
			}
			return sk.MarshalBinary()
		},
		sign: func(material, data []byte) ([]byte, error) {
			k, err := load(material)
			if err != nil {
				return nil, err
			}
			return slhdsa.SignRandomized(k, rand.Reader, slhdsa.NewMessage(data), nil)
		},
		public: func(material []byte) ([]byte, error) {
			k, err := load(material)
			if err != nil {
				return nil, err
			}
			return k.PublicKey().MarshalBinary()
		},
		verify: func(public, data, sig []byte) bool {
			pk := &slhdsa.PublicKey{ID: id}
			if pk.UnmarshalBinary(public) != nil {
				return false
			}
			return slhdsa.Verify(pk, slhdsa.NewMessage(data), sig, nil)
		},
	}
}
