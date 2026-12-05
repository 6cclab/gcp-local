package sigv4

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

func TestAWSSignatureSuite(t *testing.T) {
	dir := "testdata/aws-sig-v4-test-suite"
	cases, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	now, _ := time.Parse(timestamp, "20150830T123600Z")
	credentials := Credential{Secret: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	for _, entry := range cases {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		t.Run(name, func(t *testing.T) {
			read := func(ext string) []byte {
				data, err := os.ReadFile(filepath.Join(dir, name, name+"."+ext))
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			wire := read("sreq")
			if !bytes.Contains(wire, []byte("\n\n")) {
				wire = append(wire, '\n', '\n')
			}
			parse := func() *http.Request {
				r, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(wire)))
				if err != nil {
					t.Fatal(err)
				}
				if r.Method == http.MethodPost && r.ContentLength == 0 {
					_, body, _ := bytes.Cut(wire, []byte("\n\n"))
					r.Body = io.NopCloser(bytes.NewReader(body))
				}
				return r
			}
			if failure := Verify(parse(), "service", credentials, now); failure != nil {
				t.Fatalf("%v\n%s\n%s", failure, failure.StringToSign, failure.CanonicalRequest)
			}
			failure := Verify(parse(), "service", Credential{Secret: "wrong"}, now)
			if failure == nil || failure.StringToSign != string(read("sts")) || failure.CanonicalRequest != string(read("creq")) {
				t.Fatalf("wrong-secret response = %+v", failure)
			}
		})
	}
}

func TestSDKSigner(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	const content = "payload"
	credentials := aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test", SessionToken: "token"}
	signer := v4.NewSigner()
	makeRequest := func() *http.Request {
		r, err := http.NewRequest("PUT", "http://localhost:4566/bucket/a%20b?z=5&z=3", strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Amz-Content-Sha256", digest([]byte(content)))
		return r
	}
	opt := func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true }
	r := makeRequest()
	if err := signer.SignHTTP(context.Background(), credentials, r, digest([]byte(content)), "s3", "us-east-1", now, opt); err != nil {
		t.Fatal(err)
	}
	cred := Credential{Secret: "test", Token: "token"}
	if failure := Verify(r, "s3", cred, now); failure != nil {
		t.Fatal(failure, failure.CanonicalRequest)
	}
	if body, err := io.ReadAll(r.Body); err != nil || string(body) != content {
		t.Fatalf("restored body = %q, %v", body, err)
	}
	r.Body = io.NopCloser(strings.NewReader("tampered"))
	if failure := Verify(r, "s3", cred, now); failure == nil || failure.Code != "XAmzContentSHA256Mismatch" {
		t.Fatalf("tampered body: %v", failure)
	}

	r = makeRequest()
	q := r.URL.Query()
	q.Set("X-Amz-Expires", "60")
	r.URL.RawQuery = q.Encode()
	signedURL, headers, err := signer.PresignHTTP(context.Background(), credentials, r, digest([]byte(content)), "s3", "us-east-1", now, opt)
	if err != nil {
		t.Fatal(err)
	}
	r.URL, err = url.Parse(signedURL)
	if err != nil {
		t.Fatal(err)
	}
	r.Header = headers
	if failure := Verify(r, "s3", cred, now); failure != nil {
		t.Fatal(failure)
	}
	if failure := Verify(r, "s3", cred, now.Add(61*time.Second)); failure == nil || failure.Message != "Request has expired" {
		t.Fatalf("stale URL: %v", failure)
	}
}
