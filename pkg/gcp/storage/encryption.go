package storage

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"github.com/6cclab/stackyard/pkg/seal"
)

const blobEncryption = "_blobEncryption"

type envelope struct {
	WrappedKey []byte
	ID         string
}

type envelopeKeys interface {
	Encrypt(context.Context, *kmspb.EncryptRequest) (*kmspb.EncryptResponse, error)
	Decrypt(context.Context, *kmspb.DecryptRequest) (*kmspb.DecryptResponse, error)
}

func keyLocationCompatible(bucket, key string) bool {
	bucket, key = strings.ToLower(bucket), strings.ToLower(key)
	if bucket == "" || key == "" {
		return false
	}
	if bucket == key {
		return true
	}
	switch key {
	case "us":
		return strings.HasPrefix(bucket, "us-")
	case "eu":
		return strings.HasPrefix(bucket, "europe-") && !strings.HasPrefix(bucket, "europe-west2") && !strings.HasPrefix(bucket, "europe-west6")
	case "asia":
		return strings.HasPrefix(bucket, "asia-")
	}
	return false
}

func checkKeyLocation(bucket, name string) error {
	parts := strings.Split(name, "/")
	if len(parts) < 4 || parts[2] != "locations" || !keyLocationCompatible(bucket, parts[3]) {
		return badRequest("cloudKmsKeyLocationNotAllowed", "Cloud KMS key location not allowed.")
	}
	return nil
}

func (s *Service) writeBlob(b *stagedBlob, dst string, w objectWrite, attrs *objectAttrs) error {
	if b.encrypted {
		return b.materialize(dst, nil, "")
	}
	var name string
	json.Unmarshal(attrs.Extra["kmsKeyName"], &name)
	var key []byte
	metadata := envelope{ID: randomID()}
	if w.customerKey != nil {
		key = w.customerKey.Raw
	} else if name != "" {
		kms, ok := s.keys.(envelopeKeys)
		if !ok {
			return badRequest("invalid", "Cloud KMS encryption is unavailable.")
		}
		key = make([]byte, 32)
		rand.Read(key)
		result, err := kms.Encrypt(context.Background(), &kmspb.EncryptRequest{Name: name, Plaintext: key})
		if err != nil {
			return err
		}
		metadata.WrappedKey = result.GetCiphertext()
	} else {
		return b.materialize(dst, nil, "")
	}
	aead, err := seal.New(key)
	if err != nil {
		return err
	}
	if err := b.materialize(dst, aead, "storage-object:"+metadata.ID); err != nil {
		return err
	}
	attrs.Extra = mergeExtra(attrs.Extra, map[string]json.RawMessage{blobEncryption: mustJSON(metadata)})
	return nil
}

type readSeekCloser interface {
	io.Reader
	io.Seeker
	io.Closer
}

func (s *Service) openBlobLocked(o *objectRecord, supplied *customerKey) (readSeekCloser, error) {
	if err := checkCustomerKey(storedCustomerKeyHash(o.Extra), supplied); err != nil {
		return nil, err
	}
	var name string
	json.Unmarshal(o.Extra["kmsKeyName"], &name)
	if name != "" {
		if _, err := s.checkKey(o.Project, name, false); err != nil {
			return nil, err
		}
	}
	path := s.blobPath(o.Project, o.Bucket, o.Generation)
	var metadata envelope
	raw := o.Extra[blobEncryption]
	if raw == nil {
		return os.Open(path)
	}
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return nil, err
	}
	var key []byte
	if supplied != nil {
		key = supplied.Raw
	} else {
		kms, ok := s.keys.(envelopeKeys)
		if !ok {
			return nil, badRequest("invalid", "Cloud KMS decryption is unavailable.")
		}
		cryptoKey, _, _ := strings.Cut(name, "/cryptoKeyVersions/")
		result, err := kms.Decrypt(context.Background(), &kmspb.DecryptRequest{Name: cryptoKey, Ciphertext: metadata.WrappedKey})
		if err != nil {
			return nil, err
		}
		key = result.GetPlaintext()
	}
	aead, err := seal.New(key)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	blob := &encryptedBlob{file: file, key: aead, size: o.Size, aad: "storage-object:" + metadata.ID}
	return &encryptedReader{SectionReader: io.NewSectionReader(blob, 0, o.Size), Closer: file}, nil
}

// Temporary files use a separate key from the final object. Resumable
// sessions derive a per-upload key so a restart can continue the byte stream.
func (s *Service) uploadStagingKey(id string) ([]byte, error) {
	master, err := seal.LoadKey(filepath.Join(s.stateDir, "storage-upload.key"))
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, master)
	mac.Write([]byte("storage-staging:" + id))
	return mac.Sum(nil), nil
}

func stagingStream(key []byte, offset int64) cipher.Stream {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	} // callers always supply a generated 32-byte key
	var counter [aes.BlockSize]byte
	binary.BigEndian.PutUint64(counter[8:], uint64(offset/aes.BlockSize))
	stream := cipher.NewCTR(block, counter[:])
	if skip := offset % aes.BlockSize; skip != 0 {
		var padding [aes.BlockSize]byte
		stream.XORKeyStream(padding[:skip], padding[:skip])
	}
	return stream
}

func (b *stagedBlob) open() (io.ReadCloser, error) {
	file, err := os.Open(b.path)
	if err != nil {
		return nil, err
	}
	if len(b.stagingKey) == 0 {
		return file, nil
	}
	return &stagingReader{Reader: &cipher.StreamReader{S: stagingStream(b.stagingKey, 0), R: file}, Closer: file}, nil
}

type stagingReader struct {
	io.Reader
	io.Closer
}

func (b *stagedBlob) materialize(dst string, aead *seal.Sealer, aad string) error {
	src, err := b.open()
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	if aead == nil {
		_, err = io.Copy(out, src)
	} else {
		err = sealBlob(out, src, aead, aad)
	}
	if err == nil {
		err = out.Close()
	}
	if err != nil {
		os.Remove(dst)
	}
	return err
}

// Each chunk is independently authenticated and can be opened for a ranged
// read. Its position is authenticated as well as the blob's stable ID.
const (
	blobChunkSize = 64 * 1024
	gcmOverhead   = 12 + 16 // nonce and authentication tag from seal.Sealer
)

func chunkAAD(aad string, index int64) string {
	return aad + ":" + strconv.FormatInt(index, 10)
}

func sealBlob(dst io.Writer, src io.Reader, key *seal.Sealer, aad string) error {
	buffer := make([]byte, blobChunkSize)
	for index := int64(0); ; index++ {
		n, err := io.ReadFull(src, buffer)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if n > 0 {
			if _, writeErr := dst.Write(key.Seal(buffer[:n], chunkAAD(aad, index))); writeErr != nil {
				return writeErr
			}
		}
		if err != nil {
			return nil
		}
	}
}

type encryptedReader struct {
	*io.SectionReader
	io.Closer
}

type encryptedBlob struct {
	file *os.File
	key  *seal.Sealer
	size int64
	aad  string
}

func (b *encryptedBlob) ReadAt(p []byte, offset int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if offset < 0 {
		return 0, errors.New("negative blob offset")
	}
	var total int
	for len(p) > 0 && offset < b.size {
		index := offset / blobChunkSize
		within := offset % blobChunkSize
		size := min(blobChunkSize, b.size-index*blobChunkSize)
		ciphertext := make([]byte, size+gcmOverhead)
		if _, err := b.file.ReadAt(ciphertext, index*(blobChunkSize+gcmOverhead)); err != nil {
			return total, err
		}
		plain, err := b.key.Open(ciphertext, chunkAAD(b.aad, index))
		if err != nil {
			return total, err
		}
		n := copy(p, plain[within:])
		total += n
		p = p[n:]
		offset += int64(n)
	}
	if len(p) > 0 {
		return total, io.EOF
	}
	return total, nil
}
