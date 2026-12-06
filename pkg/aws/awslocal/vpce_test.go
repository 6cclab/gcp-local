package awslocal

import "testing"

func TestSplitVPCEndpointHost(t *testing.T) {
	for _, c := range []struct {
		host, id, rest string
		ok             bool
	}{
		{"vpce-0a1b.sqs.us-east-1.vpce.localhost", "vpce-0a1b", "sqs.us-east-1", true},
		{"vpce-0a1b.s3.us-east-1.vpce.localhost", "vpce-0a1b", "s3.us-east-1", true},
		{"photos.vpce-0a1b.s3.us-east-1.vpce.localhost", "vpce-0a1b", "photos.s3.us-east-1", true},
		{"data-000000000000.vpce-0a1b.s3.us-east-1.vpce.localhost", "vpce-0a1b", "data-000000000000.s3.us-east-1", true},
		{"sqs.us-east-1.vpce.localhost", "", "", false},
		{"vpce-0a1b.sqs.us-east-1.localhost", "", "", false},
		{"vpce-0a1b.sqs.us-east-1.vpce.example.com", "", "", false},
		{"vpce.localhost", "", "", false},
	} {
		id, rest, ok := SplitVPCEndpointHost(c.host)
		if id != c.id || rest != c.rest || ok != c.ok {
			t.Errorf("%s = %q, %q, %v; want %q, %q, %v", c.host, id, rest, ok, c.id, c.rest, c.ok)
		}
	}
}
