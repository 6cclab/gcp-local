package lambda

import (
	"bytes"
	"encoding/json"
	"net/http"

	"gcp-local/pkg/aws/kinesis"
)

// The Runtime Interface Emulator returns a streamed response only after the
// function finishes, so streaming here delivers the finished output in
// chunks. Responses to InvokeWithResponseStream and RESPONSE_STREAM function
// URLs use AWS's framing, but the first byte does not arrive before the
// function returns.
const streamChunkSize = 32 << 10

// httpIntegrationPrelude separates the JSON metadata from the body in
// the output of awslambda.HttpResponseStream.from.
var httpIntegrationPrelude = bytes.Repeat([]byte{0}, 8)

func writeEventFrame(w http.ResponseWriter, eventType, contentType string, payload []byte) error {
	headers := [][2]string{{":message-type", "event"}, {":event-type", eventType}, {":content-type", contentType}}
	if _, err := w.Write(kinesis.EventFrame(headers, payload)); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

// writeInvokeStream answers InvokeWithResponseStream with PayloadChunk events
// and a closing InvokeComplete event.
func writeInvokeStream(w http.ResponseWriter, out doc) {
	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	if version := out.str("ExecutedVersion"); version != "" {
		w.Header().Set("X-Amz-Executed-Version", version)
	}
	w.WriteHeader(out.integer("StatusCode"))
	if out.integer("StatusCode") == http.StatusNoContent {
		return
	}
	payload, _ := out["Payload"].(json.RawMessage)
	for rest := payload; len(rest) > 0; {
		n := min(len(rest), streamChunkSize)
		if writeEventFrame(w, "PayloadChunk", "application/octet-stream", rest[:n]) != nil {
			return
		}
		rest = rest[n:]
	}
	complete := doc{}
	if failure := out.str("FunctionError"); failure != "" {
		complete["ErrorCode"] = failure
		var details struct {
			ErrorMessage string `json:"errorMessage"`
		}
		if json.Unmarshal(payload, &details) == nil && details.ErrorMessage != "" {
			complete["ErrorDetails"] = details.ErrorMessage
		}
	}
	if log := out.str("LogResult"); log != "" {
		complete["LogResult"] = log
	}
	body, _ := json.Marshal(complete)
	writeEventFrame(w, "InvokeComplete", "application/json", body)
}

// splitHTTPIntegration reads the prelude awslambda.HttpResponseStream.from
// writes before the body: a JSON object, then eight NUL bytes. Output without
// that prelude reports false.
func splitHTTPIntegration(output []byte) (status int, header http.Header, body []byte, ok bool) {
	end := bytes.Index(output, httpIntegrationPrelude)
	if end < 0 || output[0] != '{' {
		return 0, nil, output, false
	}
	var meta struct {
		StatusCode int               `json:"statusCode"`
		Headers    map[string]string `json:"headers"`
		Cookies    []string          `json:"cookies"`
	}
	if json.Unmarshal(output[:end], &meta) != nil {
		return 0, nil, output, false
	}
	status = http.StatusOK
	if meta.StatusCode >= 200 && meta.StatusCode <= 599 {
		status = meta.StatusCode
	}
	header = http.Header{}
	for name, value := range meta.Headers {
		header.Add(name, value)
	}
	for _, cookie := range meta.Cookies {
		header.Add("Set-Cookie", cookie)
	}
	return status, header, output[end+len(httpIntegrationPrelude):], true
}

// writeURLStream answers a RESPONSE_STREAM function URL with chunked HTTP.
// Output without the prelude from HttpResponseStream.from is a response in
// the buffered payload format 2.0 when it parses as one, and raw body bytes
// otherwise.
func writeURLStream(w http.ResponseWriter, output []byte) {
	status, header, body, ok := splitHTTPIntegration(output)
	if !ok {
		var err error
		if status, header, body, err = MapHTTPResponse(output); err != nil {
			status, header, body = http.StatusOK, http.Header{"Content-Type": {"application/octet-stream"}}, output
		}
	}
	for name, values := range header {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.WriteHeader(status)
	flusher := http.NewResponseController(w)
	for len(body) > 0 {
		n := min(len(body), streamChunkSize)
		if _, err := w.Write(body[:n]); err != nil {
			return
		}
		flusher.Flush()
		body = body[n:]
	}
}
