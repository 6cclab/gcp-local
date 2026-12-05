package kms

// AES key wrap with padding (RFC 5649), the second half of the RSA-AES key
// wrap Cloud KMS import jobs use (PKCS #11's CKM_RSA_AES_KEY_WRAP): an
// ephemeral AES key wraps the key material, and the import job's RSA key wraps
// the ephemeral key.

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
)

var kwpIV = [4]byte{0xA6, 0x59, 0x59, 0xA6}

var errKWP = errors.New("the wrapped key isn't valid for this unwrapping key")

// kwpWrap wraps plaintext (any length from 1 byte) under an AES key.
func kwpWrap(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(plaintext) == 0 {
		return nil, errors.New("nothing to wrap")
	}
	padded := append([]byte{}, plaintext...)
	for len(padded)%8 != 0 {
		padded = append(padded, 0)
	}
	aiv := make([]byte, 8)
	copy(aiv, kwpIV[:])
	binary.BigEndian.PutUint32(aiv[4:], uint32(len(plaintext)))
	if len(padded) == 8 {
		out := make([]byte, 16)
		block.Encrypt(out, append(aiv, padded...))
		return out, nil
	}
	return wrapCore(block, aiv, padded), nil
}

// kwpUnwrap reverses kwpWrap.
func kwpUnwrap(key, wrapped []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(wrapped) < 16 || len(wrapped)%8 != 0 {
		return nil, errKWP
	}
	var aiv, padded []byte
	if len(wrapped) == 16 {
		b := make([]byte, 16)
		block.Decrypt(b, wrapped)
		aiv, padded = b[:8], b[8:]
	} else {
		aiv, padded = unwrapCore(block, wrapped)
	}
	n := int(binary.BigEndian.Uint32(aiv[4:]))
	if string(aiv[:4]) != string(kwpIV[:]) || n > len(padded) || n <= len(padded)-8 {
		return nil, errKWP
	}
	for _, b := range padded[n:] {
		if b != 0 {
			return nil, errKWP
		}
	}
	return padded[:n], nil
}

// wrapCore is RFC 3394's wrap with a given initial value.
func wrapCore(block cipher.Block, iv, plaintext []byte) []byte {
	n := len(plaintext) / 8
	a := append([]byte{}, iv...)
	r := append([]byte{}, plaintext...)
	buf := make([]byte, 16)
	for j := 0; j < 6; j++ {
		for i := 0; i < n; i++ {
			copy(buf, a)
			copy(buf[8:], r[i*8:i*8+8])
			block.Encrypt(buf, buf)
			t := uint64(n*j + i + 1)
			binary.BigEndian.PutUint64(buf[:8], binary.BigEndian.Uint64(buf[:8])^t)
			copy(a, buf[:8])
			copy(r[i*8:], buf[8:])
		}
	}
	return append(a, r...)
}

// unwrapCore is RFC 3394's unwrap; it returns the recovered initial value
// and data, and leaves checking the value to the caller.
func unwrapCore(block cipher.Block, wrapped []byte) (iv, data []byte) {
	n := len(wrapped)/8 - 1
	a := append([]byte{}, wrapped[:8]...)
	r := append([]byte{}, wrapped[8:]...)
	buf := make([]byte, 16)
	for j := 5; j >= 0; j-- {
		for i := n - 1; i >= 0; i-- {
			t := uint64(n*j + i + 1)
			binary.BigEndian.PutUint64(buf[:8], binary.BigEndian.Uint64(a)^t)
			copy(buf[8:], r[i*8:i*8+8])
			block.Decrypt(buf, buf)
			copy(a, buf[:8])
			copy(r[i*8:], buf[8:])
		}
	}
	return a, r
}
