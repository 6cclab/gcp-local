package sigv4

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestPublishedS3SigV2(t *testing.T) {
	// The S3 REST Authentication guide uses a numeric offset in its header example.
	date := "Tue, 27 Mar 2007 19:36:42 +0000"
	signedAt, err := time.Parse(time.RFC1123Z, date)
	if err != nil {
		t.Fatal(err)
	}
	credential := Credential{Secret: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	request := httptest.NewRequest("GET", "http://awsexamplebucket1.us-west-1.s3.amazonaws.com/photos/puppy.jpg", nil)
	request.Header.Set("Date", date)
	request.Header.Set("Authorization", "AWS AKIAIOSFODNN7EXAMPLE:qgk2+6Sv9/oM7G3qLEjTH1a1l1g=")
	if failure := Verify(request, "s3", credential, signedAt); failure != nil {
		t.Fatal(failure, failure.StringToSign)
	}
	if failure := Verify(request, "s3", credential, signedAt.Add(16*time.Minute)); failure == nil || failure.Code != "RequestTimeTooSkewed" {
		t.Fatalf("stale SigV2 header: %v", failure)
	}

	// The archived guide's query example uses the original virtual-hosted bucket.
	query := "http://johnsmith.s3.amazonaws.com/photos/puppy.jpg?AWSAccessKeyId=AKIAIOSFODNN7EXAMPLE&Expires=1175139620&Signature=NpgCjnDzrM%2BWFzoENXmpNDUsSn8%3D"
	request = httptest.NewRequest("GET", query, nil)
	now := time.Unix(1175139619, 0)
	if failure := Verify(request, "s3", credential, now); failure != nil {
		t.Fatal(failure, failure.StringToSign)
	}
	if failure := Verify(request, "s3", credential, now.Add(2*time.Second)); failure == nil || failure.Code != "AccessDenied" {
		t.Fatalf("stale SigV2 query: %v", failure)
	}
}
