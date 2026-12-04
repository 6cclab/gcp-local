package sns

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestMessageForProtocol(t *testing.T) {
	structured := `{"default":"d","sqs":"q","email":"e"}`
	tests := []struct {
		message, structure, protocol, want string
		ok                                 bool
	}{
		{"plain", "", "sqs", "plain", true},
		{structured, "json", "sqs", "q", true},
		{structured, "json", "http", "d", true},
		{structured, "json", "email", "e", true},
		{`{"sqs":"q"}`, "json", "http", "", false},
		{"nope", "json", "sqs", "", false},
	}
	for _, tt := range tests {
		got, err := messageForProtocol(tt.message, tt.structure, tt.protocol)
		if (err == nil) != tt.ok || got != tt.want {
			t.Errorf("messageForProtocol(%q, %q, %q) = %q, %v", tt.message, tt.structure, tt.protocol, got, err)
		}
	}
	for _, bad := range []string{`{"sqs":"q"}`, `nope`, `{"default":1}`, `{"default":"d","sqs":2}`} {
		if validateStructure(bad, "json") == nil {
			t.Errorf("validateStructure accepted %s", bad)
		}
	}
	if validateStructure(structured, "json") != nil || validateStructure("anything", "") != nil || validateStructure("x", "xml") == nil {
		t.Error("validateStructure")
	}
}

func TestValidateAttrsAndSubject(t *testing.T) {
	good := map[string]MessageAttr{
		"s": {DataType: "String", StringValue: "x"}, "c": {DataType: "String.custom", StringValue: "x"},
		"a": {DataType: "String.Array", StringValue: `["x",1]`}, "n": {DataType: "Number", StringValue: "1.5"},
		"b": {DataType: "Binary", BinaryValue: []byte{1}},
	}
	if err := validateAttrs(good); err != nil {
		t.Errorf("good attributes rejected: %v", err)
	}
	bad := []map[string]MessageAttr{
		{"s": {DataType: "String"}},
		{"a": {DataType: "String.Array", StringValue: "x"}},
		{"n": {DataType: "Number", StringValue: "x"}},
		{"b": {DataType: "Binary"}},
		{"x": {DataType: "Bool", StringValue: "true"}},
		{"AWS.x": {DataType: "String", StringValue: "x"}},
		{"a b": {DataType: "String", StringValue: "x"}},
	}
	for i, a := range bad {
		if validateAttrs(a) == nil {
			t.Errorf("bad attributes %d accepted", i)
		}
	}
	many := map[string]MessageAttr{}
	for i := range 11 {
		many[string(rune('a'+i))] = MessageAttr{DataType: "String", StringValue: "x"}
	}
	if validateAttrs(many) == nil {
		t.Error("11 attributes accepted")
	}

	for _, s := range []string{"", "Hello", strings.Repeat("a", 100)} {
		if err := validateSubject(s); err != nil {
			t.Errorf("subject %q: %v", s, err)
		}
	}
	for _, s := range []string{strings.Repeat("a", 101), "a\nb", " lead", "café"} {
		if validateSubject(s) == nil {
			t.Errorf("subject %q accepted", s)
		}
	}
}

func TestValidateEndpointAndAttrs(t *testing.T) {
	ok := [][2]string{
		{"sqs", "arn:aws:sqs:us-east-1:000000000000:q"}, {"lambda", "arn:aws:lambda:us-east-1:000000000000:function:f"},
		{"http", "http://localhost:9/x"}, {"https", "https://example.com"}, {"email", "a@b.c"}, {"sms", "+15555550100"},
		{"firehose", "arn:aws:firehose:us-east-1:000000000000:deliverystream/s"},
	}
	for _, c := range ok {
		if err := validateEndpoint(c[0], c[1]); err != nil {
			t.Errorf("%v rejected: %v", c, err)
		}
	}
	bad := [][2]string{{"fax", "x"}, {"sqs", ""}, {"sqs", "q"}, {"sqs", "arn:aws:sns:us-east-1:000000000000:t"}, {"http", "https://x"}, {"https", "x"}, {"email", "nobody"}}
	for _, c := range bad {
		if validateEndpoint(c[0], c[1]) == nil {
			t.Errorf("%v accepted", c)
		}
	}

	if err := validateSubAttrs(map[string]string{"RawMessageDelivery": "true", "FilterPolicy": `{"a":["b"]}`, "FilterPolicyScope": "MessageAttributes"}); err != nil {
		t.Errorf("valid attributes: %v", err)
	}
	for _, attrs := range []map[string]string{
		{"Bogus": "1"}, {"RawMessageDelivery": "yes"}, {"FilterPolicyScope": "Body"}, {"FilterPolicy": `{"a":"b"}`},
		{"FilterPolicy": `{"a":{"b":["c"]}}`}, {"RedrivePolicy": `{"deadLetterTargetArn":"nope"}`}, {"DeliveryPolicy": "nope"},
	} {
		if validateSubAttrs(attrs) == nil {
			t.Errorf("%v accepted", attrs)
		}
	}
}

func TestValidateTopicAttr(t *testing.T) {
	tests := []struct {
		name, value string
		fifo, ok    bool
	}{
		{"DisplayName", "x", false, true},
		{"Policy", `{"Version":"2012-10-17"}`, false, true},
		{"Policy", "nope", false, false},
		{"Policy", "", false, true},
		{"DeliveryPolicy", "nope", false, false},
		{"Bogus", "1", false, false},
		{"ContentBasedDeduplication", "true", true, true},
		{"ContentBasedDeduplication", "true", false, false},
		{"FifoTopic", "true", true, true},
		{"FifoTopic", "true", false, false},
		{"FifoTopic", "false", true, false},
		{"SQSSuccessFeedbackRoleArn", "arn", false, true},
		{"LambdaFailureFeedbackSampleRate", "50", false, true},
	}
	for _, tt := range tests {
		if err := validateTopicAttr(tt.name, tt.value, tt.fifo); (err == nil) != tt.ok {
			t.Errorf("%s=%q fifo=%v: %v, want ok=%v", tt.name, tt.value, tt.fifo, err, tt.ok)
		}
	}
}

func TestEnvelopes(t *testing.T) {
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	n := notification{MessageID: "m1", TopicARN: "arn:aws:sns:us-east-1:000000000000:t", Subject: "s", Message: "hello", Timestamp: at,
		Attrs: map[string]MessageAttr{"k": {DataType: "String", StringValue: "v"}, "b": {DataType: "Binary", BinaryValue: []byte("hi")}}}
	var env map[string]any
	if err := json.Unmarshal(notificationEnvelope(n, "us-east-1", "arn:sub", "http://h"), &env); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"Type": "Notification", "MessageId": "m1", "Subject": "s", "Message": "hello", "Timestamp": "2026-12-04T12:00:00.000Z", "UnsubscribeURL": "http://h/?Action=Unsubscribe&SubscriptionArn=arn%3Asub"} {
		if env[k] != want {
			t.Errorf("%s = %v, want %s", k, env[k], want)
		}
	}
	attrs := env["MessageAttributes"].(map[string]any)
	if attrs["b"].(map[string]any)["Value"] != "aGk=" || attrs["k"].(map[string]any)["Type"] != "String" {
		t.Errorf("MessageAttributes = %v", attrs)
	}
	n.Subject, n.Attrs = "", nil
	var bare map[string]any
	json.Unmarshal(notificationEnvelope(n, "us-east-1", "arn:sub", "http://h"), &bare)
	if _, ok := bare["Subject"]; ok {
		t.Error("an empty Subject should be left out")
	}
	if _, ok := bare["MessageAttributes"]; ok {
		t.Error("no MessageAttributes should be left out")
	}

	var ev struct {
		Records []struct{ Sns map[string]any }
	}
	if err := json.Unmarshal(lambdaEvent(n, "us-east-1", "arn:sub", "http://h"), &ev); err != nil || len(ev.Records) != 1 {
		t.Fatalf("lambda event: %v", err)
	}
	if ev.Records[0].Sns["Subject"] != nil || ev.Records[0].Sns["UnsubscribeUrl"] == nil || ev.Records[0].Sns["MessageAttributes"] == nil {
		t.Errorf("lambda record = %v", ev.Records[0].Sns)
	}
	if a, b := contentDedup("x"), contentDedup("x"); a != b || len(a) != 64 || a == contentDedup("y") {
		t.Error("contentDedup")
	}
}

func TestEditPermissionPreservesCustomPolicy(t *testing.T) {
	const raw = `{"Version":"2012-10-17","Id":"custom","Statement":{"Sid":"existing","Effect":"Deny","Condition":{"Bool":{"aws:SecureTransport":false}}}}`
	rawWithGrant, err := editPermission(raw, "grant", map[string]any{"Sid": "grant", "Effect": "Allow"})
	if err != nil {
		t.Fatal(err)
	}
	restored, err := editPermission(rawWithGrant, "grant", nil)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Version, Id string
		Statement   []json.RawMessage
	}
	if err := json.Unmarshal([]byte(restored), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != "2012-10-17" || doc.Id != "custom" || len(doc.Statement) != 1 ||
		string(doc.Statement[0]) != `{"Sid":"existing","Effect":"Deny","Condition":{"Bool":{"aws:SecureTransport":false}}}` {
		t.Fatalf("restored policy = %s", restored)
	}
}
