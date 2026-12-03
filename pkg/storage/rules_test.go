package storage

import (
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestValidateBucketName(t *testing.T) {
	valid := []string{"abc", "my-bucket", "my_bucket.example.com", "a1b", strings.Repeat("a", 63), strings.Repeat("a", 63) + "." + strings.Repeat("b", 63)}
	invalid := []string{"ab", "-abc", "abc-", "ABC", "a..b", "a b", "192.168.0.1", "goog-bucket", "my-google-bucket", ".hidden", "../x", strings.Repeat("a", 64)}
	for _, n := range valid {
		if err := validateBucketName(n); err != nil {
			t.Errorf("%q: %v", n, err)
		}
	}
	for _, n := range invalid {
		if validateBucketName(n) == nil {
			t.Errorf("%q: want error", n)
		}
	}
}

func TestValidateObjectName(t *testing.T) {
	valid := []string{"a", "dir/", "a//b", "../x", "dir/../x", "ünïcode", strings.Repeat("a", 1024)}
	invalid := []string{"", ".", "..", "a\nb", "a\rb", "\xff", strings.Repeat("a", 1025), ".well-known/acme-challenge/x"}
	for _, n := range valid {
		if err := validateObjectName(n); err != nil {
			t.Errorf("%q: %v", n, err)
		}
	}
	for _, n := range invalid {
		if validateObjectName(n) == nil {
			t.Errorf("%q: want error", n)
		}
	}
}

func names(entries []listEntry, idx []int) []string {
	out := []string{}
	for _, i := range idx {
		out = append(out, entries[i].Name)
	}
	return out
}

func entriesOf(ns ...string) []listEntry {
	out := make([]listEntry, len(ns))
	for i, n := range ns {
		out[i] = listEntry{Name: n}
	}
	return out
}

func TestListPageDelimiter(t *testing.T) {
	entries := entriesOf("a.txt", "dir/", "dir/x", "dir/y/z", "docs/1", "e.txt")
	tests := []struct {
		name         string
		q            listQuery
		wantItems    []string
		wantPrefixes []string
	}{
		{"flat", listQuery{}, []string{"a.txt", "dir/", "dir/x", "dir/y/z", "docs/1", "e.txt"}, nil},
		{"top level", listQuery{Delimiter: "/"}, []string{"a.txt", "e.txt"}, []string{"dir/", "docs/"}},
		{"inside dir", listQuery{Prefix: "dir/", Delimiter: "/"}, []string{"dir/", "dir/x"}, []string{"dir/y/"}},
		{"trailing delimiter", listQuery{Delimiter: "/", IncludeTrailingDelimiter: true}, []string{"a.txt", "dir/", "e.txt"}, []string{"dir/", "docs/"}},
		{"offsets", listQuery{StartOffset: "dir/x", EndOffset: "e"}, []string{"dir/x", "dir/y/z", "docs/1"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			idx, prefixes, next, err := listPage(entries, tt.q)
			if err != nil {
				t.Fatal(err)
			}
			if got := names(entries, idx); !reflect.DeepEqual(got, tt.wantItems) {
				t.Errorf("items %v, want %v", got, tt.wantItems)
			}
			if !reflect.DeepEqual(prefixes, tt.wantPrefixes) {
				t.Errorf("prefixes %v, want %v", prefixes, tt.wantPrefixes)
			}
			if next != "" {
				t.Errorf("unexpected next page token")
			}
		})
	}
}

// Paging at every page size must give the same items and prefixes, in the same
// order, as one big page. This covers pages that end on a delimiter group.
func TestListPagePagingMatchesSinglePage(t *testing.T) {
	entries := entriesOf("a", "b/1", "b/2", "b/3", "c", "d/1", "d/x/2", "e")
	versions := []listEntry{{"a", 1}, {"a", 2}, {"b", 5}, {"c/1", 3}, {"c/1", 4}}
	for _, set := range [][]listEntry{entries, versions} {
		for _, delim := range []string{"", "/"} {
			all, allPrefixes, _, err := listPage(set, listQuery{Delimiter: delim})
			if err != nil {
				t.Fatal(err)
			}
			for size := 1; size <= len(set)+1; size++ {
				var items []int
				var prefixes []string
				token := ""
				for pages := 0; ; pages++ {
					if pages > len(set)+1 {
						t.Fatalf("delimiter %q size %d: paging doesn't end", delim, size)
					}
					idx, p, next, err := listPage(set, listQuery{Delimiter: delim, MaxResults: size, PageToken: token})
					if err != nil {
						t.Fatal(err)
					}
					if len(idx)+len(p) > size {
						t.Fatalf("delimiter %q size %d: page has %d results", delim, size, len(idx)+len(p))
					}
					items, prefixes = append(items, idx...), append(prefixes, p...)
					if next == "" {
						break
					}
					token = next
				}
				if !reflect.DeepEqual(items, all) || !reflect.DeepEqual(prefixes, allPrefixes) {
					t.Errorf("delimiter %q size %d: got %v %v, want %v %v", delim, size, items, prefixes, all, allPrefixes)
				}
			}
		}
	}
}

func TestListPageBadToken(t *testing.T) {
	if _, _, _, err := listPage(entriesOf("a"), listQuery{PageToken: "!!"}); err == nil {
		t.Fatal("want error")
	}
}

func TestParseUploadRange(t *testing.T) {
	tests := []struct {
		in   string
		want uploadRange
	}{
		{"bytes 0-99/*", uploadRange{HasData: true, First: 0, Last: 99, Total: -1}},
		{"bytes 100-199/200", uploadRange{HasData: true, First: 100, Last: 199, Total: 200}},
		{"bytes */200", uploadRange{Total: 200}},
		{"bytes */*", uploadRange{Total: -1}},
		{"bytes */0", uploadRange{Total: 0}},
		{"bytes 0-*/*", uploadRange{HasData: true, First: 0, Last: -1, ToEnd: true, Total: -1}},
		{"bytes 5-*/11", uploadRange{HasData: true, First: 5, Last: -1, ToEnd: true, Total: 11}},
	}
	for _, tt := range tests {
		got, err := parseUploadRange(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("%q: got %+v, %v; want %+v", tt.in, got, err, tt.want)
		}
	}
	for _, bad := range []string{"", "0-99/*", "bytes 0-99", "bytes 5-4/*", "bytes 0-200/200", "bytes a-b/*", "bytes -1-5/*", "bytes 0-1/x", "bytes 12-*/11", "bytes x-*/*"} {
		if _, err := parseUploadRange(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func i64(n int64) *int64 { return &n }

func TestConditionsCheck(t *testing.T) {
	tests := []struct {
		name     string
		c        conditions
		exists   bool
		gen, mg  int64
		read     bool
		wantCode int // 0 = passes
	}{
		{"none", conditions{}, true, 5, 1, false, 0},
		{"create-only, absent", conditions{IfGenerationMatch: i64(0)}, false, 0, 0, false, 0},
		{"create-only, present", conditions{IfGenerationMatch: i64(0)}, true, 5, 1, false, 412},
		{"generation match", conditions{IfGenerationMatch: i64(5)}, true, 5, 1, false, 0},
		{"generation mismatch", conditions{IfGenerationMatch: i64(4)}, true, 5, 1, false, 412},
		{"generation match, absent", conditions{IfGenerationMatch: i64(5)}, false, 0, 0, false, 412},
		{"metageneration match", conditions{IfMetagenerationMatch: i64(2)}, true, 5, 2, false, 0},
		{"metageneration match, absent", conditions{IfMetagenerationMatch: i64(0)}, false, 0, 0, false, 412},
		{"not-match fails on write", conditions{IfGenerationNotMatch: i64(5)}, true, 5, 1, false, 412},
		{"not-match fails on read", conditions{IfGenerationNotMatch: i64(5)}, true, 5, 1, true, 304},
		{"metageneration not-match fails on read", conditions{IfMetagenerationNotMatch: i64(1)}, true, 5, 1, true, 304},
		{"not-match passes", conditions{IfGenerationNotMatch: i64(4)}, true, 5, 1, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.c.check(tt.exists, tt.gen, tt.mg, tt.read)
			got := 0
			if err != nil {
				got = asAPIError(err).Code
			}
			if got != tt.wantCode {
				t.Fatalf("got %d (%v), want %d", got, err, tt.wantCode)
			}
		})
	}
}

func TestParseConditions(t *testing.T) {
	c, err := parseConditions(url.Values{"ifSourceGenerationMatch": {"7"}, "ifGenerationMatch": {"9"}}, "ifSource")
	if err != nil || c.IfGenerationMatch == nil || *c.IfGenerationMatch != 7 || c.IfMetagenerationMatch != nil {
		t.Fatalf("got %+v, %v", c, err)
	}
	if _, err := parseConditions(url.Values{"ifGenerationMatch": {"x"}}, "if"); err == nil {
		t.Fatal("want error")
	}
}

func TestSignedURLExpiry(t *testing.T) {
	v4 := url.Values{"X-Goog-Algorithm": {"GOOG4-RSA-SHA256"}, "X-Goog-Date": {"20261203T120000Z"}, "X-Goog-Expires": {"900"}, "X-Goog-Signature": {"abc"}}
	exp, signed, err := signedURLExpiry(v4)
	if err != nil || !signed || !exp.Equal(time.Date(2026, 12, 3, 12, 15, 0, 0, time.UTC)) {
		t.Errorf("v4: %v %v %v", exp, signed, err)
	}

	v2 := url.Values{"GoogleAccessId": {"sa@x"}, "Expires": {"1796299200"}, "Signature": {"abc"}}
	exp, signed, err = signedURLExpiry(v2)
	if err != nil || !signed || exp.Unix() != 1796299200 {
		t.Errorf("v2: %v %v %v", exp, signed, err)
	}

	if _, signed, err := signedURLExpiry(url.Values{"generation": {"1"}}); signed || err != nil {
		t.Errorf("unsigned: %v %v", signed, err)
	}
	bad := url.Values{"X-Goog-Date": {"20261203T120000Z"}, "X-Goog-Expires": {"604801"}}
	if _, _, err := signedURLExpiry(bad); err == nil {
		t.Error("expiry over 7 days: want error")
	}
}

func TestPredefinedACL(t *testing.T) {
	acl, err := predefinedBucketACL("publicRead", "123")
	if err != nil || !reflect.DeepEqual(acl, []ACLRule{{"project-owners-123", "OWNER"}, {"allUsers", "READER"}}) {
		t.Errorf("publicRead: %v %v", acl, err)
	}
	if acl, _ := predefinedBucketACL("", "123"); len(acl) != 3 {
		t.Errorf("default should be projectPrivate, got %v", acl)
	}
	if _, err := predefinedBucketACL("bogus", "123"); err == nil {
		t.Error("bogus bucket ACL: want error")
	}
	if _, err := predefinedObjectACL("publicReadWrite", "123"); err == nil {
		t.Error("publicReadWrite isn't valid for objects")
	}
	if err := validateRole("WRITER", false); err == nil {
		t.Error("WRITER isn't valid on objects")
	}
}

func TestExtraFields(t *testing.T) {
	body := map[string]json.RawMessage{
		"name":      json.RawMessage(`"b"`), // modelled
		"etag":      json.RawMessage(`"x"`), // server-managed
		"cors":      json.RawMessage(`[{"maxAgeSeconds":1}]`),
		"lifecycle": json.RawMessage(`null`),
	}
	extra := extraFields(body, bucketModeled, bucketManaged)
	if len(extra) != 2 || string(extra["cors"]) != `[{"maxAgeSeconds":1}]` || string(extra["lifecycle"]) != "null" {
		t.Fatalf("got %v", extra)
	}

	merged := mergeExtra(map[string]json.RawMessage{"lifecycle": json.RawMessage(`{"rule":[]}`), "website": json.RawMessage(`{}`)}, extra)
	if _, ok := merged["lifecycle"]; ok || string(merged["cors"]) == "" || string(merged["website"]) != "{}" {
		t.Fatalf("merged %v", merged)
	}

	out, err := withExtra(struct {
		Name string `json:"name"`
	}{"b"}, map[string]json.RawMessage{"name": json.RawMessage(`"spoofed"`), "cors": json.RawMessage(`[]`)})
	if err != nil || string(out) != `{"cors":[],"name":"b"}` {
		t.Fatalf("withExtra: %s %v", out, err)
	}
}
