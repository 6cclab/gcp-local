package firehose

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"testing"
)

func TestHTTPEndpointFormat(t *testing.T) {
	batch := &deliveryBatch{
		ID: "batch", RequestTime: 1234, Records: []bufferedRecord{{Data: []byte("record")}},
		Dest: destRec{Config: object{
			"EndpointConfiguration": object{"Url": "http://localhost:8080/input", "AccessKey": "key"},
			"RequestConfiguration": object{"ContentEncoding": "GZIP", "CommonAttributes": []any{
				object{"AttributeName": "env", "AttributeValue": "test"},
			}},
		}},
	}
	req, err := httpEndpointRequest(t.Context(), "arn", batch)
	if err != nil {
		t.Fatal(err)
	}
	defer req.Body.Close()
	if req.Method != http.MethodPost || req.URL.Path != "/input" {
		t.Fatalf("request = %v %v", req.Method, req.URL)
	}
	for key, value := range map[string]string{
		"Content-Type": "application/json", "Content-Encoding": "gzip",
		"X-Amz-Firehose-Access-Key": "key", "X-Amz-Firehose-Request-Id": "batch",
		"X-Amz-Firehose-Protocol-Version": "1.0", "X-Amz-Firehose-Source-Arn": "arn",
		"X-Amz-Firehose-Common-Attributes": `{"commonAttributes":{"env":"test"}}`,
	} {
		if got := req.Header.Get(key); got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
	z, err := gzip.NewReader(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	body, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte(`{"requestId":"batch","timestamp":1234,"records":[{"data":"cmVjb3Jk"}]}`)
	if !bytes.Equal(body, want) {
		t.Errorf("body = %s, want %s", body, want)
	}
}

func TestVerifyEndpointResponse(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		ok     bool
	}{
		{200, `{"requestId":"batch","timestamp":0}`, true},
		{201, `{"requestId":"batch","timestamp":0}`, false},
		{200, `{"requestId":"different","timestamp":0}`, false},
		{200, `{"requestId":"batch"}`, false},
		{200, `{"requestId":"batch","timestamp":"1234"}`, false},
		{200, `{"requestId":"batch","timestamp":null}`, false},
		{200, `invalid`, false},
	} {
		if err := verifyEndpointResponse(tc.status, []byte(tc.body), "batch"); (err == nil) != tc.ok {
			t.Errorf("status %d body %s: %v", tc.status, tc.body, err)
		}
	}
}
