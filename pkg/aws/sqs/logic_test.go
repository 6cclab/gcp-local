package sqs

import (
	"crypto/md5"
	"encoding/hex"
	"reflect"
	"strings"
	"testing"
)

func TestMD5OfAttributes(t *testing.T) {
	// The algorithm from the SQS developer guide, written out by hand: names
	// sorted, each as len+name, len+type, a transport byte and len+value.
	want := []byte{}
	want = append(want, 0, 0, 0, 1, 'a', 0, 0, 0, 6, 'S', 't', 'r', 'i', 'n', 'g', 1, 0, 0, 0, 2, 'h', 'i')
	want = append(want, 0, 0, 0, 1, 'b', 0, 0, 0, 6, 'B', 'i', 'n', 'a', 'r', 'y', 2, 0, 0, 0, 2, 0xde, 0xad)
	sum := md5.Sum(want)
	got := MD5OfAttributes(map[string]Attr{
		"b": {DataType: "Binary", BinaryValue: []byte{0xde, 0xad}},
		"a": {DataType: "String", StringValue: "hi"},
	})
	if got != hex.EncodeToString(sum[:]) {
		t.Errorf("MD5OfAttributes = %s, want %x", got, sum)
	}
	if MD5OfAttributes(nil) != "" {
		t.Error("no attributes should have no digest")
	}
	// Number takes the string transport, with its custom suffix kept in the type.
	n := MD5OfAttributes(map[string]Attr{"n": {DataType: "Number.int", StringValue: "7"}})
	s := MD5OfAttributes(map[string]Attr{"n": {DataType: "String.int", StringValue: "7"}})
	if n == s {
		t.Error("the data type is part of the digest")
	}
}

func TestValidateMessageAttrs(t *testing.T) {
	tooMany := map[string]Attr{}
	for i := range 11 {
		tooMany[string(rune('a'+i))] = Attr{DataType: "String", StringValue: "x"}
	}
	tests := []struct {
		name  string
		attrs map[string]Attr
		ok    bool
	}{
		{"string", map[string]Attr{"a": {DataType: "String", StringValue: "x"}}, true},
		{"custom type", map[string]Attr{"a": {DataType: "String.json", StringValue: "{}"}}, true},
		{"number", map[string]Attr{"a": {DataType: "Number", StringValue: "-1.5"}}, true},
		{"binary", map[string]Attr{"a": {DataType: "Binary", BinaryValue: []byte{1}}}, true},
		{"empty string", map[string]Attr{"a": {DataType: "String"}}, false},
		{"bad number", map[string]Attr{"a": {DataType: "Number", StringValue: "x"}}, false},
		{"empty binary", map[string]Attr{"a": {DataType: "Binary"}}, false},
		{"unknown type", map[string]Attr{"a": {DataType: "Boolean", StringValue: "true"}}, false},
		{"no type", map[string]Attr{"a": {StringValue: "x"}}, false},
		{"reserved prefix", map[string]Attr{"AWS.x": {DataType: "String", StringValue: "x"}}, false},
		{"amazon prefix", map[string]Attr{"amazon.x": {DataType: "String", StringValue: "x"}}, false},
		{"leading period", map[string]Attr{".x": {DataType: "String", StringValue: "x"}}, false},
		{"consecutive periods", map[string]Attr{"a..b": {DataType: "String", StringValue: "x"}}, false},
		{"bad character", map[string]Attr{"a b": {DataType: "String", StringValue: "x"}}, false},
		{"eleven", tooMany, false},
	}
	for _, tt := range tests {
		if err := validateMessageAttrs(tt.attrs); (err == nil) != tt.ok {
			t.Errorf("%s: err = %v, want ok=%v", tt.name, err, tt.ok)
		}
	}
}

func TestMatchesName(t *testing.T) {
	tests := []struct {
		filters []string
		name    string
		want    bool
	}{
		{nil, "a", false},
		{[]string{"All"}, "a", true},
		{[]string{".*"}, "a.b", true},
		{[]string{"a"}, "a", true},
		{[]string{"a"}, "ab", false},
		{[]string{"order.*"}, "order.id", true},
		{[]string{"order.*"}, "customer.id", false},
		{[]string{"x", "y"}, "y", true},
	}
	for _, tt := range tests {
		if got := matchesName(tt.filters, tt.name); got != tt.want {
			t.Errorf("matchesName(%v, %q) = %v", tt.filters, tt.name, got)
		}
	}
}

func TestFifoPick(t *testing.T) {
	v := func(g string) fifoRow { return fifoRow{Group: g, Visible: true} }
	inflight := func(g string) fifoRow { return fifoRow{Group: g, InFlight: true} }
	delayed := func(g string) fifoRow { return fifoRow{Group: g} }
	tests := []struct {
		name string
		rows []fifoRow
		max  int
		want []int
	}{
		{"one group in order", []fifoRow{v("a"), v("a"), v("a")}, 10, []int{0, 1, 2}},
		{"max", []fifoRow{v("a"), v("a"), v("a")}, 2, []int{0, 1}},
		{"in flight blocks its group", []fifoRow{inflight("a"), v("a"), v("b")}, 10, []int{2}},
		{"in flight later in the group still blocks", []fifoRow{v("a"), inflight("a")}, 10, nil},
		{"delayed holds back the rest of its group", []fifoRow{delayed("a"), v("a"), v("b")}, 10, []int{2}},
		{"groups interleave", []fifoRow{v("a"), v("b"), v("a")}, 10, []int{0, 1, 2}},
		{"none", nil, 10, nil},
	}
	for _, tt := range tests {
		if got := fifoPick(tt.rows, tt.max); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: picked %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestDedupID(t *testing.T) {
	if id, ok := dedupID("x", "body", false); !ok || id != "x" {
		t.Errorf("explicit id: %q %v", id, ok)
	}
	if _, ok := dedupID("", "body", false); ok {
		t.Error("no id and no content-based dedup should fail")
	}
	a, _ := dedupID("", "body", true)
	b, _ := dedupID("", "body", true)
	c, _ := dedupID("", "other", true)
	if a != b || a == c || len(a) != 64 {
		t.Errorf("content-based ids: %s %s %s", a, b, c)
	}
	if dedupKey("queue", "g1", "x") != dedupKey("queue", "g2", "x") {
		t.Error("queue scope ignores the group")
	}
	if dedupKey("messageGroup", "g1", "x") == dedupKey("messageGroup", "g2", "x") {
		t.Error("messageGroup scope includes the group")
	}
}

func TestReceiptHandle(t *testing.T) {
	h := newHandle("msg-1", "random")
	if id, ok := decodeHandle(h); !ok || id != "msg-1" {
		t.Errorf("decode = %q %v", id, ok)
	}
	for _, bad := range []string{"", "!!!", "bm9jb2xvbg"} {
		if _, ok := decodeHandle(bad); ok {
			t.Errorf("%q decoded", bad)
		}
	}
}

func TestParseRedrivePolicy(t *testing.T) {
	arn := "arn:aws:sqs:us-east-1:000000000000:dlq"
	for _, p := range []string{
		`{"deadLetterTargetArn":"` + arn + `","maxReceiveCount":3}`,
		`{"deadLetterTargetArn":"` + arn + `","maxReceiveCount":"3"}`,
	} {
		if got, n, err := ParseRedrivePolicy(p); err != nil || got != arn || n != 3 {
			t.Errorf("%s: %q %d %v", p, got, n, err)
		}
	}
	for _, p := range []string{
		`nope`,
		`{"maxReceiveCount":3}`,
		`{"deadLetterTargetArn":"arn:aws:sns:us-east-1:000000000000:t","maxReceiveCount":3}`,
		`{"deadLetterTargetArn":"` + arn + `","maxReceiveCount":0}`,
		`{"deadLetterTargetArn":"` + arn + `","maxReceiveCount":1001}`,
		`{"deadLetterTargetArn":"` + arn + `"}`,
	} {
		if _, _, err := ParseRedrivePolicy(p); err == nil {
			t.Errorf("%s was accepted", p)
		}
	}
}

func TestQueueAttrs(t *testing.T) {
	bad := []struct {
		attrs map[string]string
		fifo  bool
	}{
		{map[string]string{"Nope": "1"}, false},
		{map[string]string{"VisibilityTimeout": "43201"}, false},
		{map[string]string{"VisibilityTimeout": "x"}, false},
		{map[string]string{"DelaySeconds": "901"}, false},
		{map[string]string{"MaximumMessageSize": "1023"}, false},
		{map[string]string{"MessageRetentionPeriod": "59"}, false},
		{map[string]string{"ReceiveMessageWaitTimeSeconds": "21"}, false},
		{map[string]string{"Policy": "nope"}, false},
		{map[string]string{"ContentBasedDeduplication": "true"}, false},
		{map[string]string{"FifoQueue": "true"}, false},
		{map[string]string{"ContentBasedDeduplication": "maybe"}, true},
		{map[string]string{"DeduplicationScope": "global"}, true},
	}
	for _, tt := range bad {
		if err := validateQueueAttrs(tt.attrs, tt.fifo); err == nil {
			t.Errorf("%v (fifo=%v) was accepted", tt.attrs, tt.fifo)
		}
	}
	if err := validateQueueAttrs(map[string]string{"VisibilityTimeout": "0", "Policy": "", "FifoQueue": "true", "DeduplicationScope": "messageGroup"}, true); err != nil {
		t.Errorf("valid attributes rejected: %v", err)
	}

	std := effectiveAttrs(map[string]string{"VisibilityTimeout": "060"}, false)
	if std["VisibilityTimeout"] != "60" || std["DelaySeconds"] != "0" || std["SqsManagedSseEnabled"] != "true" {
		t.Errorf("standard defaults = %v", std)
	}
	if _, ok := std["FifoQueue"]; ok {
		t.Error("a standard queue reports no FIFO attributes")
	}
	fifo := effectiveAttrs(map[string]string{"FifoQueue": "true"}, true)
	if fifo["DeduplicationScope"] != "queue" || fifo["ContentBasedDeduplication"] != "false" {
		t.Errorf("FIFO defaults = %v", fifo)
	}

	stored := map[string]string{"VisibilityTimeout": "60"}
	if d := attrDiff(stored, map[string]string{"VisibilityTimeout": "60", "DelaySeconds": "0"}, false); d != "" {
		t.Errorf("same attributes differ on %s", d)
	}
	if d := attrDiff(stored, map[string]string{"VisibilityTimeout": "61"}, false); d != "VisibilityTimeout" {
		t.Errorf("diff = %q", d)
	}
}

func TestQueueNames(t *testing.T) {
	for name, fifo := range map[string]bool{"orders": false, "a_b-c": false, strings.Repeat("a", 80): false, "orders.fifo": true} {
		if err := validQueueName(name, fifo); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	for name, fifo := range map[string]bool{"": false, "a.b": false, strings.Repeat("a", 81): false, "orders": true, "a b": false, "x.fifo": false} {
		if err := validQueueName(name, fifo); err == nil {
			t.Errorf("%q (fifo=%v) was accepted", name, fifo)
		}
	}
}

func TestValidBody(t *testing.T) {
	if !validBody("hello\n\t\r \U0001F600") {
		t.Error("ordinary text rejected")
	}
	for _, bad := range []string{"a\x00b", "a\x01b", "a￾b", "a\xffb"} {
		if validBody(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestMoveBudget(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		now                    int64
		rate                   int
		remaining, limit, next int64
	}{
		{"clock moved backwards", 0, 500, 5000, 0, 1000},
		{"partial second", 1999, 500, 5000, 0, 1000},
		{"exact second", 2000, 1, 10, 1, 2000},
		{"several seconds", 4300, 500, 5000, 1500, 4000},
		{"limited by backlog", 4300, 500, 7, 7, 4000},
		{"empty backlog", 4300, 500, 0, 0, 4000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit, next := moveBudget(1000, tc.now, tc.rate, tc.remaining)
			if limit != tc.limit || next != tc.next {
				t.Fatalf("moveBudget = (%d, %d), want (%d, %d)", limit, next, tc.limit, tc.next)
			}
		})
	}
}
