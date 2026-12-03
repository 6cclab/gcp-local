package pubsub

import (
	"reflect"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseName(t *testing.T) {
	p, id, err := parseName("projects/my-project/topics/orders.v1", "topics")
	if err != nil || p != "my-project" || id != "orders.v1" {
		t.Fatalf("got %q %q %v", p, id, err)
	}
	for _, bad := range []string{
		"projects/my-project/topics/ab",         // too short
		"projects/my-project/topics/1abc",       // starts with a digit
		"projects/my-project/topics/goog-x",     // reserved prefix
		"projects/my-project/subscriptions/abc", // wrong kind
		"projects/../topics/abc",                // bad project
		"topics/abc",
	} {
		if _, _, err := parseName(bad, "topics"); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestFilter(t *testing.T) {
	msg := map[string]string{"region": "eu-west", "kind": "order", "iana.org/lang": "en"}
	tests := []struct {
		filter string
		want   bool
	}{
		{``, true},
		{`attributes:region`, true},
		{`attributes:missing`, false},
		{`attributes.kind = "order"`, true},
		{`attributes.kind != "order"`, false},
		{`attributes.missing != "x"`, true},
		{`hasPrefix(attributes.region, "eu-")`, true},
		{`hasPrefix(attributes.region, "us-")`, false},
		{`NOT attributes:region`, false},
		{`-attributes:missing`, true},
		{`attributes.kind = "order" AND attributes:region`, true},
		{`attributes.kind = "refund" OR hasPrefix(attributes.region, "eu")`, true},
		{`(attributes.kind = "refund" OR attributes.kind = "order") AND NOT attributes:missing`, true},
		{`attributes."iana.org/lang" = "en"`, true},
	}
	for _, tt := range tests {
		f, err := parseFilter(tt.filter)
		if err != nil {
			t.Errorf("%q: %v", tt.filter, err)
			continue
		}
		if got := f(msg); got != tt.want {
			t.Errorf("%q: got %v, want %v", tt.filter, got, tt.want)
		}
	}
	for _, bad := range []string{`attributes.kind = order`, `foo:bar`, `(attributes:x`, `attributes.kind ==`, `attributes:x AND`, `"unterminated`} {
		if _, err := parseFilter(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: want InvalidArgument, got %v", bad, err)
		}
	}
}

func TestBackoff(t *testing.T) {
	if d := backoff(0, 0, false, 3); d != 0 {
		t.Errorf("no policy: %v", d)
	}
	for attempts, want := range map[int64]time.Duration{1: 10 * time.Second, 2: 20 * time.Second, 3: 40 * time.Second, 10: 100 * time.Second} {
		if d := backoff(10*time.Second, 100*time.Second, true, attempts); d != want {
			t.Errorf("attempt %d: %v, want %v", attempts, d, want)
		}
	}
}

func TestDeliverable(t *testing.T) {
	now := time.Unix(1000, 0)
	later := now.Add(time.Minute)
	rows := []pending{
		{MessageID: 1, OrderingKey: "a", Leased: true},
		{MessageID: 2, OrderingKey: "a"}, // waits for 1 when ordered
		{MessageID: 3, OrderingKey: "b"},
		{MessageID: 4, OrderingKey: "b"}, // one per key at a time
		{MessageID: 5, ReadyAt: later},   // backing off
		{MessageID: 6},
	}
	if got := deliverable(rows, now, false, 10); !reflect.DeepEqual(got, []int{1, 2, 3, 5}) {
		t.Errorf("unordered: %v", got)
	}
	if got := deliverable(rows, now, true, 10); !reflect.DeepEqual(got, []int{2, 5}) {
		t.Errorf("ordered: %v", got)
	}
	if got := deliverable(rows, now, false, 2); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Errorf("max: %v", got)
	}
}
