package protocol

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
)

func TestRPCv2CBOR(t *testing.T) {
	type payload struct {
		Timestamp *Time  `json:"Timestamp,omitempty"`
		Blob      []byte `json:"Blob,omitempty"`
		Value     *int   `json:"Value,omitempty"`
	}
	table := NewTable("example")
	Register(table, "Echo", func(_ context.Context, p *payload) (*payload, error) { return p, nil })
	Register(table, "Reject", func(_ context.Context, _ *payload) (*payload, error) { return nil, Invalid("Invalid input.") })
	handler := RPCv2CBORHandler(table, "Example")
	stamp := time.Unix(100, 123456000).UTC()
	call := func(op string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/service/Example/operation/"+op, bytes.NewReader(body))
		req.Header.Set("Smithy-Protocol", "rpc-v2-cbor")
		req.Header.Set("X-Amzn-Query-Mode", "true")
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Header().Get("Smithy-Protocol") != "rpc-v2-cbor" || out.Header().Get("Content-Type") != "application/cbor" || out.Header().Get("X-Amzn-RequestId") == "" {
			t.Fatalf("headers = %v", out.Header())
		}
		return out
	}
	raw, err := cbor.Marshal(map[string]any{"Timestamp": cbor.Tag{Number: 1, Content: 100.123456}, "Blob": []byte{1, 2}, "Value": 0})
	if err != nil {
		t.Fatal(err)
	}
	out := call("Echo", raw)
	var result payload
	if err := cbor.Unmarshal(out.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if out.Code != 200 || result.Timestamp == nil || result.Timestamp.Sub(stamp).Abs() > time.Microsecond || !bytes.Equal(result.Blob, []byte{1, 2}) || result.Value == nil || *result.Value != 0 {
		t.Fatalf("echo = %d %+v", out.Code, result)
	}
	for _, test := range []struct {
		op    string
		input []byte
		code  string
	}{
		{"Echo", []byte{0xff}, "SerializationException"},
		{"Reject", nil, "ValidationError"},
	} {
		out := call(test.op, test.input)
		var e map[string]string
		if err := cbor.Unmarshal(out.Body.Bytes(), &e); err != nil {
			t.Fatal(err)
		}
		if out.Code != 400 || e["__type"] != test.code || e["message"] == "" || out.Header().Get("X-Amzn-Query-Error") != test.code+";Sender" {
			t.Fatalf("error = %d %v %v", out.Code, e, out.Header())
		}
	}
}
