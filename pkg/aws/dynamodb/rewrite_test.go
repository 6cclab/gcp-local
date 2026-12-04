package dynamodb

import (
	"strings"
	"testing"
)

func TestARNRewriting(t *testing.T) {
	caller := `{"TableArn":"arn:aws:dynamodb:eu-west-1:111111111111:table/orders","StreamArn":"arn:aws:dynamodb:eu-west-1:111111111111:table/orders/stream/2026-12-04T00:00:00.000","Other":"arn:aws:dynamodb:us-east-1:111111111111:table/x"}`
	local := toLocal([]byte(caller), "111111111111", "eu-west-1")
	want := `{"TableArn":"arn:aws:dynamodb:ddblocal:000000000000:table/orders","StreamArn":"arn:aws:dynamodb:ddblocal:000000000000:table/orders/stream/2026-12-04T00:00:00.000","Other":"arn:aws:dynamodb:us-east-1:111111111111:table/x"}`
	if string(local) != want {
		t.Errorf("toLocal = %s", local)
	}
	// Another region's ARN is left alone, so DynamoDB Local reports it
	// missing rather than finding this region's table.
	if back := fromLocal(local, "111111111111", "eu-west-1"); string(back) != caller {
		t.Errorf("fromLocal = %s", back)
	}
}

func TestAuthorization(t *testing.T) {
	got := authorization("111111111111", "eu-west-1", "20261204")
	if !strings.HasPrefix(got, "AWS4-HMAC-SHA256 Credential=111111111111/20261204/eu-west-1/dynamodb/aws4_request,") {
		t.Errorf("authorization = %s", got)
	}
}

func TestCRC(t *testing.T) {
	// The CRC-32 check value: "123456789" is 0xCBF43926.
	if got := crc([]byte("123456789")); got != "3421780262" {
		t.Errorf("crc = %s", got)
	}
}

func TestLocalError(t *testing.T) {
	for body, want := range map[string][2]string{
		`{"__type":"com.amazonaws.dynamodb.v20120810#ResourceNotFoundException","Message":"Cannot do operations on a non-existent table"}`: {"ResourceNotFoundException", "Cannot do operations on a non-existent table"},
		`{"__type":"com.amazon.coral.validate#ValidationException","message":"bad"}`:                                                       {"ValidationException", "bad"},
	} {
		code, msg := localError([]byte(body))
		if code != want[0] || msg != want[1] {
			t.Errorf("localError(%s) = %q %q", body, code, msg)
		}
	}
}

func TestTableFromARN(t *testing.T) {
	cases := []struct {
		arn   string
		table string
		ok    bool
	}{
		{"arn:aws:dynamodb:eu-west-1:111111111111:table/orders", "orders", true},
		{"arn:aws:dynamodb:eu-west-1:111111111111:table/orders/index/by-day", "", false},
		{"arn:aws:dynamodb:us-east-1:111111111111:table/orders", "", false},
		{"arn:aws:dynamodb:eu-west-1:222222222222:table/orders", "", false},
		{"arn:aws:dynamodb:eu-west-1:111111111111:table/", "", false},
	}
	for _, c := range cases {
		table, ok := tableFromARN(c.arn, "111111111111", "eu-west-1")
		if table != c.table || ok != c.ok {
			t.Errorf("tableFromARN(%s) = %q %v", c.arn, table, ok)
		}
	}
}

func TestWithWarmThroughput(t *testing.T) {
	in := `{"Table":{"TableName":"t1","ItemCount":12345678901234,"GlobalSecondaryIndexes":[{"IndexName":"a"},{"IndexName":"b","WarmThroughput":{"Status":"UPDATING"}}]}}`
	got := string(withWarmThroughput([]byte(in)))
	for _, want := range []string{
		`"TableName":"t1","WarmThroughput":{"ReadUnitsPerSecond":12000,"WriteUnitsPerSecond":4000,"Status":"ACTIVE"}`,
		`"IndexName":"a","WarmThroughput":{"ReadUnitsPerSecond":12000`,
		`"IndexName":"b","WarmThroughput":{"Status":"UPDATING"}`, // kept as DynamoDB Local sent it
		`"ItemCount":12345678901234`, // large numbers survive
	} {
		if !strings.Contains(got, want) {
			t.Errorf("withWarmThroughput lacks %s:\n%s", want, got)
		}
	}
	if got := string(withWarmThroughput([]byte(`{"TableNames":["t1"]}`))); got != `{"TableNames":["t1"]}` {
		t.Errorf("a response without a table changed: %s", got)
	}
	if got := string(withWarmThroughput([]byte(`not json`))); got != `not json` {
		t.Errorf("unreadable body changed: %s", got)
	}
}

func TestWithoutField(t *testing.T) {
	out, tags, err := withoutField([]byte(`{"TableName":"t1","Tags":[{"Key":"a","Value":"b"}]}`), "Tags")
	if err != nil || string(out) != `{"TableName":"t1"}` || string(tags) != `[{"Key":"a","Value":"b"}]` {
		t.Errorf("withoutField = %s %s %v", out, tags, err)
	}
	out, tags, err = withoutField([]byte(`{"TableName":"t1"}`), "Tags")
	if err != nil || string(out) != `{"TableName":"t1"}` || tags != nil {
		t.Errorf("no field = %s %s %v", out, tags, err)
	}
}
