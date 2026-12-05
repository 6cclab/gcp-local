package lambda

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestBuildHTTPEvent(t *testing.T) {
	req := httptest.NewRequest("POST", "http://example.test/a%2Fb?q=x+y&q=z&empty", nil)
	req.RemoteAddr = "[2001:db8::1]:4321"
	req.Header.Add("X-Repeat", "one")
	req.Header.Add("X-Repeat", "two")
	req.Header.Set("User-Agent", "event-test")
	req.Header.Add("Cookie", "first=one; second=two")
	req.Header.Add("Cookie", "third=three")
	req.Header.Set("Content-Type", "application/octet-stream")
	at := time.Date(2026, 12, 4, 12, 1, 2, 3e6, time.FixedZone("EST", -5*3600))
	meta := HTTPEventContext{
		RouteKey: "$default", Stage: "$default", AccountID: "000000000000",
		DomainName: "example.test", DomainPrefix: "example", APIID: "example", RequestID: "request", Time: at,
	}
	var event doc
	if err := json.Unmarshal(BuildHTTPEvent(req, []byte{0xff, 0x01}, meta), &event); err != nil {
		t.Fatal(err)
	}
	if event.str("version") != "2.0" || event.str("routeKey") != "$default" || event.str("rawPath") != "/a%2Fb" ||
		event.str("rawQueryString") != "q=x+y&q=z&empty" || event.str("body") != "/wE=" || event["isBase64Encoded"] != true {
		t.Fatalf("event = %+v", event)
	}
	if headers := event.obj("headers"); headers.str("x-repeat") != "one,two" || headers.str("host") != "example.test" || headers["cookie"] != nil {
		t.Fatalf("headers = %+v", headers)
	}
	if want := []string{"first=one", "second=two", "third=three"}; !reflect.DeepEqual(stringsOf(event["cookies"]), want) {
		t.Fatalf("cookies = %v, want %v", event["cookies"], want)
	}
	if query := event.obj("queryStringParameters"); query.str("q") != "x y,z" || query["empty"] != "" {
		t.Fatalf("query = %+v", query)
	}
	context := event.obj("requestContext")
	if context.str("time") != "04/Dec/2026:17:01:02 +0000" || context["timeEpoch"] != float64(at.UnixMilli()) ||
		context.str("requestId") != "request" || context.str("domainName") != "example.test" ||
		context.str("apiId") != "example" || context.str("accountId") != "000000000000" ||
		context.str("stage") != "$default" || context.str("domainPrefix") != "example" {
		t.Fatalf("requestContext = %+v", context)
	}
	if info := context.obj("http"); info.str("sourceIp") != "2001:db8::1" || info.str("path") != "/a%2Fb" ||
		info.str("protocol") != "HTTP/1.1" || info.str("method") != "POST" || info.str("userAgent") != "event-test" {
		t.Fatalf("HTTP context = %+v", info)
	}

	req = httptest.NewRequest("GET", "/", nil)
	var empty doc
	if err := json.Unmarshal(BuildHTTPEvent(req, nil, meta), &empty); err != nil {
		t.Fatal(err)
	}
	if empty["body"] != nil || empty["cookies"] != nil || empty["queryStringParameters"] != nil || empty["isBase64Encoded"] != false {
		t.Fatalf("empty request event = %+v", empty)
	}
}

func TestMapHTTPResponse(t *testing.T) {
	for _, input := range []string{`{"value":42}`, `["a","b"]`, `"hello"`, `42`, `true`, `null`} {
		status, headers, body, err := MapHTTPResponse(json.RawMessage(input))
		if err != nil || status != 200 || headers.Get("Content-Type") != "application/json" || string(body) != input {
			t.Errorf("map %s = %d %v %q %v", input, status, headers, body, err)
		}
	}
	status, headers, body, err := MapHTTPResponse(json.RawMessage(`{"statusCode":202,"headers":{"x-value":"ok"},"cookies":["a=1","b=2"],"body":"aGVsbG8=","isBase64Encoded":true}`))
	if err != nil || status != 202 || headers.Get("X-Value") != "ok" ||
		!reflect.DeepEqual(headers.Values("Set-Cookie"), []string{"a=1", "b=2"}) || string(body) != "hello" {
		t.Fatalf("map explicit response = %d %v %q %v", status, headers, body, err)
	}
	for _, input := range []string{`oops`, `{"statusCode":999}`, `{"statusCode":"200"}`, `{"statusCode":200,"body":"!","isBase64Encoded":true}`} {
		if _, _, _, err := MapHTTPResponse(json.RawMessage(input)); err == nil {
			t.Errorf("accepted invalid response %s", input)
		}
	}
}
