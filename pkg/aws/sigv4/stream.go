package sigv4

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

func verifyChunks(r *http.Request, body, key []byte, date, scope, previous, mode string) *Error {
	invalid := &Error{Code: "InvalidRequest", Message: "Invalid aws-chunked body."}
	signed := mode != "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	withTrailer := strings.HasSuffix(mode, "-TRAILER")
	name := strings.ToLower(r.Header.Get("X-Amz-Trailer"))
	var checksum hash.Hash
	if withTrailer {
		checksum = trailerHash(name)
		if checksum == nil {
			return invalid
		}
	}
	var total int
	for {
		line, rest, ok := bytes.Cut(body, []byte("\r\n"))
		if !ok {
			return invalid
		}
		size, signature, _ := strings.Cut(string(line), ";chunk-signature=")
		n, err := strconv.ParseUint(size, 16, 63)
		if err != nil || n > uint64(len(rest)) {
			return invalid
		}
		chunk := rest[:int(n)]
		body = rest[int(n):]
		if signed {
			message := strings.Join([]string{algorithm + "-PAYLOAD", date, scope, previous, digest(nil), digest(chunk)}, "\n")
			if !matches(key, message, signature) {
				return &Error{Code: "SignatureDoesNotMatch", Message: mismatch, StringToSign: message}
			}
			previous = signature
		} else if signature != "" {
			return invalid
		}
		if n == 0 {
			break
		}
		if !bytes.HasPrefix(body, []byte("\r\n")) {
			return invalid
		}
		body = body[2:]
		total += len(chunk)
		if checksum != nil {
			checksum.Write(chunk)
		}
	}
	if size := r.Header.Get("X-Amz-Decoded-Content-Length"); size != "" && size != strconv.Itoa(total) {
		return invalid
	}
	if !withTrailer {
		if !bytes.Equal(body, []byte("\r\n")) {
			return invalid
		}
		return nil
	}
	line, rest, ok := bytes.Cut(body, []byte("\r\n"))
	actualName, value, found := strings.Cut(string(line), ":")
	if !ok || !found || actualName != name {
		return invalid
	}
	value = strings.TrimSpace(value)
	if signed {
		line, rest, ok = bytes.Cut(rest, []byte("\r\n"))
		signature, found := strings.CutPrefix(string(line), "x-amz-trailer-signature:")
		if !ok || !found {
			return invalid
		}
		message := strings.Join([]string{algorithm + "-TRAILER", date, scope, previous, digest([]byte(name + ":" + value + "\n"))}, "\n")
		if !matches(key, message, signature) {
			return &Error{Code: "SignatureDoesNotMatch", Message: mismatch, StringToSign: message}
		}
	}
	// SDKs can end the embedded trailer at EOF or with a blank line.
	if len(rest) != 0 && !bytes.Equal(rest, []byte("\r\n")) {
		return invalid
	}
	if value != base64.StdEncoding.EncodeToString(checksum.Sum(nil)) {
		return &Error{Code: "BadDigest", Message: "The checksum you specified did not match what we received."}
	}
	return nil
}

func trailerHash(name string) hash.Hash {
	switch name {
	case "x-amz-checksum-crc32":
		return crc32.NewIEEE()
	case "x-amz-checksum-crc32c":
		return crc32.New(crc32.MakeTable(crc32.Castagnoli))
	case "x-amz-checksum-crc64nvme":
		return crc64.New(crc64.MakeTable(0x9a6c9329ac4bc9b5))
	case "x-amz-checksum-sha1":
		return sha1.New()
	case "x-amz-checksum-sha256":
		return sha256.New()
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
