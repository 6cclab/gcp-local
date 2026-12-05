package protocol

import (
	"compress/gzip"
	"fmt"
	"net/http"
	"strings"
)

// CompressedRequests decodes gzip request bodies before handing them to a
// codec. It preserves that codec's response format for decoding errors.
func CompressedRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encoding := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
		if encoding == "" || encoding == "identity" {
			next.ServeHTTP(w, r)
			return
		}

		req := r.Clone(r.Context())
		req.Header.Del("Content-Encoding")
		req.Header.Del("Content-Length")
		req.ContentLength = -1
		if encoding != "gzip" {
			req.Body = requestBodyError{fmt.Errorf("unsupported content encoding %q", encoding)}
		} else {
			compressed := http.MaxBytesReader(w, r.Body, maxBody)
			defer compressed.Close()
			decoded, err := gzip.NewReader(compressed)
			if err != nil {
				req.Body = requestBodyError{err}
			} else {
				defer decoded.Close()
				req.Body = http.MaxBytesReader(w, decoded, maxBody)
			}
		}
		next.ServeHTTP(w, req)
	})
}

type requestBodyError struct{ err error }

func (b requestBodyError) Read([]byte) (int, error) { return 0, b.err }
func (b requestBodyError) Close() error             { return nil }
