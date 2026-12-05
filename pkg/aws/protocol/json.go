package protocol

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// maxBody bounds a JSON or query request body. AWS's own limits are lower
// for every operation these protocols carry (SQS's 1 MiB message is the largest).
const maxBody = 16 << 20

// JSONHandler serves a table over awsJson: POST with X-Amz-Target
// "<targetPrefix>.<Operation>" and a JSON body. version is "1.0" or "1.1",
// which only changes the response Content-Type.
func JSONHandler(t *Table, targetPrefix, version string) http.Handler {
	return JSONHandlerWithBodyLimit(t, targetPrefix, version, maxBody)
}

// JSONHandlerWithBodyLimit serves awsJson operations with a service-specific request size limit.
func JSONHandlerWithBodyLimit(t *Table, targetPrefix, version string, bodyLimit int64) http.Handler {
	contentType := "application/x-amz-json-" + version
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix, name, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
		if prefix != targetPrefix {
			WriteJSONError(w, contentType, Errorf(http.StatusBadRequest, "UnknownOperationException", "%s doesn't accept the target %q.", t.Service, r.Header.Get("X-Amz-Target")))
			return
		}
		op, ok := t.Op(name)
		if !ok {
			WriteJSONError(w, contentType, Errorf(http.StatusBadRequest, "UnknownOperationException", "aws-local doesn't emulate %s %s yet.", t.Service, name))
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bodyLimit))
		if err != nil {
			WriteJSONError(w, contentType, Errorf(http.StatusBadRequest, "SerializationException", "Couldn't read the request: %v", err))
			return
		}
		in := op.NewInput()
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, in); err != nil {
				WriteJSONError(w, contentType, Errorf(http.StatusBadRequest, "SerializationException", "The request body isn't valid for %s: %v", name, err))
				return
			}
		}
		out, err := op.Call(r.Context(), in)
		if err != nil {
			WriteJSONError(w, contentType, AsError(err))
			return
		}
		data, err := json.Marshal(out)
		if err != nil {
			WriteJSONError(w, contentType, AsError(err))
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Amzn-Requestid", RequestID())
		w.Write(data)
	})
}

// WriteJSONError writes an awsJson error. SDKs read the code from __type or
// X-Amzn-Errortype; awsQuery-compatible services also send
// x-amzn-query-error, which SDKs prefer when it's there.
func WriteJSONError(w http.ResponseWriter, contentType string, e *Error) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Amzn-Requestid", RequestID())
	w.Header().Set("X-Amzn-Errortype", e.Code)
	if e.QueryCode != "" {
		w.Header().Set("X-Amzn-Query-Error", e.QueryCode+";"+e.Fault())
	}
	w.WriteHeader(e.Status)
	json.NewEncoder(w).Encode(map[string]string{"__type": e.Code, "message": e.Message})
}
