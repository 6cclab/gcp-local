package protocol

import (
	"io"
	"net/http"
	"strings"

	"github.com/fxamacker/cbor/v2"
)

var rpcDecode, _ = (cbor.DecOptions{
	DupMapKey: cbor.DupMapKeyEnforcedAPF, MaxNestedLevels: 32,
	FieldNameMatching: cbor.FieldNameMatchingCaseSensitive,
}).DecMode()

var rpcTime, _ = (cbor.EncOptions{Time: cbor.TimeUnixDynamic, TimeTag: cbor.EncTagRequired}).EncMode()

func (t Time) MarshalCBOR() ([]byte, error)     { return rpcTime.Marshal(t.Time) }
func (t *Time) UnmarshalCBOR(data []byte) error { return rpcDecode.Unmarshal(data, &t.Time) }

// RPCv2CBORHandler serves the Smithy RPC v2 CBOR protocol for a service shape.
func RPCv2CBORHandler(t *Table, serviceShape string) http.Handler {
	prefix := "/service/" + serviceShape + "/operation/"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Smithy-Protocol", "rpc-v2-cbor")
		w.Header().Set("X-Amzn-RequestId", RequestID())
		write := func(status int, value any) {
			data, err := cbor.Marshal(value)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/cbor")
			w.WriteHeader(status)
			w.Write(data)
		}
		fail := func(err error) {
			e := AsError(err)
			if r.Header.Get("X-Amzn-Query-Mode") == "true" {
				code := e.QueryCode
				if code == "" {
					code = e.Code
				}
				w.Header().Set("X-Amzn-Query-Error", code+";"+e.Fault())
			}
			write(e.Status, e.wireDocument())
		}
		name, found := strings.CutPrefix(r.URL.Path, prefix)
		op, ok := t.Op(name)
		if r.Method != http.MethodPost || !found || !ok {
			fail(Errorf(http.StatusNotFound, "UnknownOperationException", "Unknown operation %q.", name))
			return
		}
		in := op.NewInput()
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err == nil && len(body) > 0 {
			err = rpcDecode.Unmarshal(body, in)
		}
		if err != nil {
			fail(Errorf(http.StatusBadRequest, "SerializationException", "Couldn't decode %s: %v", name, err))
			return
		}
		out, err := op.Call(r.Context(), in)
		if err != nil {
			fail(err)
			return
		}
		if !hasMembers(op.output) {
			w.WriteHeader(http.StatusOK)
			return
		}
		write(http.StatusOK, out)
	})
}

// WriteCBORError serves a failure detected before RPC dispatch.
func WriteCBORError(w http.ResponseWriter, r *http.Request, e *Error) {
	w.Header().Set("Smithy-Protocol", "rpc-v2-cbor")
	w.Header().Set("X-Amzn-RequestId", RequestID())
	if r.Header.Get("X-Amzn-Query-Mode") == "true" {
		code := e.QueryCode
		if code == "" {
			code = e.Code
		}
		w.Header().Set("X-Amzn-Query-Error", code+";"+e.Fault())
	}
	data, err := cbor.Marshal(e.wireDocument())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/cbor")
	w.WriteHeader(e.Status)
	w.Write(data)
}
