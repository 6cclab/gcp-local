package edge

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func sigv4(key, region, service string) string {
	return "AWS4-HMAC-SHA256 Credential=" + key + "/20261204/" + region + "/" + service + "/aws4_request, SignedHeaders=host;x-amz-date, Signature=abc"
}

func testEdge() *Edge {
	e := New(nil, "eu-west-1")
	ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	e.Handle("sqs", ok, "AmazonSQS")
	e.Handle("sts", ok)
	e.Handle("s3", ok)
	e.UnsignedActions("sts", "AssumeRoleWithWebIdentity")
	return e
}

func TestRoute(t *testing.T) {
	e := testEdge()
	cases := []struct {
		name      string
		req       func() *http.Request
		service   string
		viaTarget bool
	}{
		{"json target wins over scope", func() *http.Request {
			r := httptest.NewRequest("POST", "/", strings.NewReader("{}"))
			r.Header.Set("X-Amz-Target", "AmazonSQS.SendMessage")
			r.Header.Set("Authorization", sigv4("test", "us-east-1", "sqs"))
			return r
		}, "sqs", true},
		{"unknown target names its prefix", func() *http.Request {
			r := httptest.NewRequest("POST", "/", nil)
			r.Header.Set("X-Amz-Target", "AWSGlue.GetJobs")
			return r
		}, "AWSGlue", true},
		{"signing scope", func() *http.Request {
			r := httptest.NewRequest("POST", "/", strings.NewReader("Action=GetCallerIdentity"))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Authorization", sigv4("test", "us-east-1", "sts"))
			return r
		}, "sts", false},
		{"presigned url scope", func() *http.Request {
			return httptest.NewRequest("GET", "/bucket/key?X-Amz-Credential=test%2F20261204%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Signature=x", nil)
		}, "s3", false},
		{"unsigned query action", func() *http.Request {
			r := httptest.NewRequest("POST", "/", strings.NewReader("Action=AssumeRoleWithWebIdentity&RoleArn=x"))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			return r
		}, "sts", false},
		{"unsigned anything else is s3", func() *http.Request {
			return httptest.NewRequest("GET", "/public-bucket/file.txt", nil)
		}, "s3", false},
		{"an s3 upload's body isn't read as a form", func() *http.Request {
			r := httptest.NewRequest("PUT", "/bucket/key", strings.NewReader("Action=AssumeRoleWithWebIdentity"))
			return r
		}, "s3", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			service, viaTarget := e.Route(c.req())
			if service != c.service || viaTarget != c.viaTarget {
				t.Errorf("Route = %q, %v; want %q, %v", service, viaTarget, c.service, c.viaTarget)
			}
		})
	}
}

func TestCaller(t *testing.T) {
	creds, err := awslocal.OpenCredentials(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer creds.Close()
	issued := awslocal.Identity{AccessKey: "ASIAISSUED", Secret: "s", Account: "222222222222",
		Arn: "arn:aws:sts::222222222222:assumed-role/app/s1", UserID: "AROAX:s1", Expires: time.Unix(2000000000, 0)}
	if err := creds.Put(issued); err != nil {
		t.Fatal(err)
	}
	e := New(creds, "eu-west-1")
	req := func(auth string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		return r
	}
	cases := []struct {
		name string
		auth string
		want protocol.Caller
	}{
		{"no credentials: default account and region", "",
			protocol.Caller{Account: "000000000000", Region: "eu-west-1", Arn: "arn:aws:iam::000000000000:root", UserID: "000000000000"}},
		{"any key: default account, scope's region", sigv4("test", "ap-south-1", "sqs"),
			protocol.Caller{Account: "000000000000", Region: "ap-south-1", AccessKey: "test", Arn: "arn:aws:iam::000000000000:root", UserID: "000000000000"}},
		{"12-digit key: that account", sigv4("111111111111", "us-west-2", "sqs"),
			protocol.Caller{Account: "111111111111", Region: "us-west-2", AccessKey: "111111111111", Arn: "arn:aws:iam::111111111111:root", UserID: "111111111111"}},
		{"issued key: its identity", sigv4("ASIAISSUED", "us-east-1", "sts"),
			protocol.Caller{Account: "222222222222", Region: "us-east-1", AccessKey: "ASIAISSUED", Arn: issued.Arn, UserID: issued.UserID}},
		{"bad region: default region", sigv4("test", "nowhere", "sqs"),
			protocol.Caller{Account: "000000000000", Region: "eu-west-1", AccessKey: "test", Arn: "arn:aws:iam::000000000000:root", UserID: "000000000000"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := e.Caller(req(c.auth)); got != c.want {
				t.Errorf("Caller = %+v\nwant     %+v", got, c.want)
			}
		})
	}
}

func TestNotEmulated(t *testing.T) {
	e := testEdge()
	e.Disable("sts")

	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Amz-Target", "AWSGlue.GetJobs")
	w := httptest.NewRecorder()
	e.ServeHTTP(w, r)
	if w.Code != http.StatusNotImplemented || !strings.Contains(w.Body.String(), "doesn't emulate AWSGlue") {
		t.Errorf("unknown target: %d %s", w.Code, w.Body)
	}

	r = httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", sigv4("test", "us-east-1", "sts"))
	w = httptest.NewRecorder()
	e.ServeHTTP(w, r)
	if w.Code != http.StatusNotImplemented || !strings.Contains(w.Body.String(), "turned off") {
		t.Errorf("disabled service: %d %s", w.Code, w.Body)
	}
}

// SSO OIDC's unsigned paths look like S3 buckets: only its JSON calls go to it.
func TestSSOOIDCRoute(t *testing.T) {
	e := testEdge()
	e.Handle("sso-oidc", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	token := httptest.NewRequest("POST", "/token", strings.NewReader(`{"clientId":"c"}`))
	token.Header.Set("Content-Type", "application/json")
	if service, _ := e.Route(token); service != "sso-oidc" {
		t.Errorf("JSON POST /token routed to %q", service)
	}
	upload := httptest.NewRequest("POST", "/token", strings.NewReader("--b\r\n"))
	upload.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	if service, _ := e.Route(upload); service != "s3" {
		t.Errorf("form upload to bucket token routed to %q", service)
	}
}
