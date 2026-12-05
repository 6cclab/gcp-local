package s3

import (
	"bufio"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// crc64NVME is the CRC-64/NVME table. Go's crc64 takes the reversed
// polynomial and applies the all-ones init and final xor CRC-64/NVME uses.
var crc64NVME = crc64.MakeTable(0x9a6c9329ac4bc9b5)

// defaultChecksum is what S3 computes for an object uploaded without a
// checksum, so a later GET with checksum mode on still gets one.
const defaultChecksum = "CRC64NVME"

// checksumAlgs are S3's checksum algorithms, by header suffix.
var checksumAlgs = []string{"CRC32", "CRC32C", "CRC64NVME", "SHA1", "SHA256"}

func newChecksum(alg string) hash.Hash {
	switch strings.ToUpper(alg) {
	case "CRC32":
		return crc32.NewIEEE()
	case "CRC32C":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli))
	case "CRC64NVME":
		return crc64.New(crc64NVME)
	case "SHA1":
		return sha1.New()
	case "SHA256":
		return sha256.New()
	}
	return nil
}

func encodeChecksum(h hash.Hash) string { return base64.StdEncoding.EncodeToString(h.Sum(nil)) }

func checksumHeader(alg string) string { return "x-amz-checksum-" + strings.ToLower(alg) }

// requestedChecksum is the checksum a request asks S3 to check: the
// algorithm, and the value when it came in a header ("" when it comes in an
// aws-chunked trailer, read after the body).
func requestedChecksum(r *http.Request) (alg, value string) {
	for _, a := range checksumAlgs {
		if v := r.Header.Get(checksumHeader(a)); v != "" {
			return a, v
		}
	}
	if t := r.Header.Get("X-Amz-Trailer"); t != "" {
		for _, a := range checksumAlgs {
			if strings.EqualFold(strings.TrimSpace(t), checksumHeader(a)) {
				return a, ""
			}
		}
	}
	if a := r.Header.Get("X-Amz-Sdk-Checksum-Algorithm"); a != "" {
		return strings.ToUpper(a), ""
	}
	if a := r.Header.Get("X-Amz-Checksum-Algorithm"); a != "" {
		return strings.ToUpper(a), ""
	}
	return "", ""
}

// isChunked reports whether a body is in aws-chunked encoding: SigV4
// streaming uploads, which current SDKs use to send a checksum trailer.
func isChunked(r *http.Request) bool {
	if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return true
	}
	for _, enc := range strings.Split(r.Header.Get("Content-Encoding"), ",") {
		if strings.TrimSpace(enc) == "aws-chunked" {
			return true
		}
	}
	return false
}

// contentEncoding is the Content-Encoding to store: without aws-chunked,
// which describes the upload, not the object.
func contentEncoding(r *http.Request) string {
	var keep []string
	for _, enc := range strings.Split(r.Header.Get("Content-Encoding"), ",") {
		if enc = strings.TrimSpace(enc); enc != "" && enc != "aws-chunked" {
			keep = append(keep, enc)
		}
	}
	return strings.Join(keep, ",")
}

// chunkedReader decodes aws-chunked: "<hex size>[;chunk-signature=...]\r\n
// <data>\r\n" chunks, a zero-size chunk, then trailer headers and a blank
// line. Chunk signatures aren't checked, as no signature is.
type chunkedReader struct {
	r        *bufio.Reader
	left     int64 // bytes left in the current chunk
	done     bool
	trailers map[string]string
}

func newChunkedReader(r io.Reader) *chunkedReader {
	return &chunkedReader{r: bufio.NewReader(r), trailers: map[string]string{}}
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if c.done {
		return 0, io.EOF
	}
	if c.left == 0 {
		line, err := c.r.ReadString('\n')
		if err != nil {
			return 0, fmt.Errorf("aws-chunked body: %w", io.ErrUnexpectedEOF)
		}
		sizeText, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		size, err := strconv.ParseInt(sizeText, 16, 64)
		if err != nil || size < 0 {
			return 0, fmt.Errorf("aws-chunked body: bad chunk size %q", sizeText)
		}
		if size == 0 {
			c.done = true
			for {
				t, err := c.r.ReadString('\n')
				t = strings.TrimSpace(t)
				if t == "" || err != nil {
					break
				}
				if k, v, ok := strings.Cut(t, ":"); ok {
					c.trailers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
				}
			}
			return 0, io.EOF
		}
		c.left = size
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if c.left == 0 && err == nil {
		// Each chunk's data ends with CRLF.
		if _, err := c.r.Discard(2); err != nil {
			return n, fmt.Errorf("aws-chunked body: %w", io.ErrUnexpectedEOF)
		}
	}
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// body returns a request's object bytes and, once read, the trailers.
func body(r *http.Request) (io.Reader, func() map[string]string) {
	if isChunked(r) {
		c := newChunkedReader(r.Body)
		return c, func() map[string]string { return c.trailers }
	}
	return r.Body, func() map[string]string { return nil }
}
