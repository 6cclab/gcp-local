package apigateway

import (
	"bytes"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/sigv4"
)

// In-process integration calls pass the edge's signature check when it is on:
// the account id is the access key and "test" its secret.
func TestSignLocalPassesVerification(t *testing.T) {
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"QueueUrl":"http://localhost/000000000000/jobs","MessageBody":"hi"}`)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	if err := signLocal(t.Context(), req, body, "000000000000", "us-east-1", "sqs", at); err != nil {
		t.Fatal(err)
	}
	if failure := sigv4.Verify(req, "sqs", sigv4.Credential{Secret: "test"}, at); failure != nil {
		t.Fatalf("Verify = %s: %s", failure.Code, failure.Message)
	}
	req.Header.Set("Content-Type", "text/plain") // a signed header changed after signing
	if failure := sigv4.Verify(req, "sqs", sigv4.Credential{Secret: "test"}, at); failure == nil {
		t.Fatal("Verify accepted a request changed after signing")
	}
}
