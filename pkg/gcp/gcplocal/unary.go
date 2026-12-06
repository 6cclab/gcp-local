package gcplocal

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// ReadUnary decodes a JSON or gRPC request while retaining its original wire
// data for a reverse proxy. It is only for unary RPCs.
func ReadUnary(r *http.Request, grpc bool, m proto.Message) error {
	const limit = 32 << 20
	body := r.Body
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return err
	}
	if len(data) > limit {
		return fmt.Errorf("request exceeds %d bytes", limit)
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	if !grpc {
		return (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, m)
	}
	if len(data) < 5 || int(binary.BigEndian.Uint32(data[1:5])) != len(data)-5 {
		return fmt.Errorf("invalid unary gRPC frame")
	}
	switch data[0] {
	case 0:
		data = data[5:]
	case 1:
		if r.Header.Get("Grpc-Encoding") != "gzip" {
			return fmt.Errorf("unsupported gRPC encoding")
		}
		z, err := gzip.NewReader(bytes.NewReader(data[5:]))
		if err != nil {
			return err
		}
		defer z.Close()
		data, err = io.ReadAll(io.LimitReader(z, limit+1))
		if err != nil {
			return err
		}
		if len(data) > limit {
			return fmt.Errorf("decompressed request exceeds %d bytes", limit)
		}
	default:
		return fmt.Errorf("invalid gRPC compression flag")
	}
	return proto.Unmarshal(data, m)
}
