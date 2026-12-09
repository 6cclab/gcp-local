package kms

import (
	"bytes"
	"testing"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func TestParseRef(t *testing.T) {
	c := protocol.Caller{Account: "111111111111", Region: "eu-west-1"}
	cases := []struct {
		ref   string
		want  target
		fails bool
	}{
		{"1234abcd-12ab-34cd-56ef-1234567890ab", target{"111111111111", "eu-west-1", "1234abcd-12ab-34cd-56ef-1234567890ab", ""}, false},
		{"alias/app", target{"111111111111", "eu-west-1", "", "alias/app"}, false},
		{"arn:aws:kms:us-east-1:222222222222:key/abc", target{"222222222222", "us-east-1", "abc", ""}, false},
		{"arn:aws:kms:us-east-1:222222222222:alias/team/app", target{"222222222222", "us-east-1", "", "alias/team/app"}, false},
		{"arn:aws:s3:::bucket", target{}, true},
		{"arn:aws:kms:us-east-1:222222222222:grant/x", target{}, true},
		{"", target{}, true},
	}
	for _, tc := range cases {
		got, err := parseRef(c, tc.ref)
		if (err != nil) != tc.fails || (!tc.fails && got != tc.want) {
			t.Errorf("parseRef(%q) = %+v, %v", tc.ref, got, err)
		}
	}
}

func TestBlobRoundTripBindsContextAndKey(t *testing.T) {
	mat := randomBytes(32)
	blob, err := sealBlob(mat, "key-1", []byte("data"), map[string]string{"b": "2", "a": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := blobKeyID(blob); id != "key-1" {
		t.Errorf("blob key id = %q", id)
	}
	// Context order doesn't matter.
	if got, err := openBlob(mat, blob, map[string]string{"a": "1", "b": "2"}); err != nil || !bytes.Equal(got, []byte("data")) {
		t.Errorf("open = %q, %v", got, err)
	}
	if _, err := openBlob(mat, blob, map[string]string{"a": "1"}); err == nil {
		t.Error("opened with a partial context")
	}
	if _, err := openBlob(randomBytes(32), blob, map[string]string{"a": "1", "b": "2"}); err == nil {
		t.Error("opened with another key")
	}
	if _, err := blobKeyID([]byte{9, 1, 2}); err == nil {
		t.Error("read a key id from a blob with an unknown version")
	}
}

func TestDigestOf(t *testing.T) {
	d, _, err := digestOf("ECDSA_SHA_256", "RAW", []byte("m"))
	if err != nil || len(d) != 32 {
		t.Fatalf("raw digest = %d bytes, %v", len(d), err)
	}
	if _, _, err := digestOf("ECDSA_SHA_256", "DIGEST", []byte("short")); err == nil {
		t.Error("a 5-byte digest accepted for SHA-256")
	}
	if got, _, err := digestOf("RSASSA_PSS_SHA_512", "DIGEST", make([]byte, 64)); err != nil || len(got) != 64 {
		t.Errorf("digest passthrough: %v", err)
	}
}
