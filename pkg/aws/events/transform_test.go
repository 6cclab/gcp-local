package events

import (
	"encoding/json"
	"testing"
)

func mustDecode(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestJSONPath(t *testing.T) {
	doc := mustDecode(t, `{"source":"aws.ec2","detail":{"state":"running","count":3,"list":["a",{"k":"v"}],"odd-key":1},"resources":[]}`)
	cases := []struct {
		path string
		want string // JSON, or "" for not found
	}{
		{"$", `{"detail":{"count":3,"list":["a",{"k":"v"}],"odd-key":1,"state":"running"},"resources":[],"source":"aws.ec2"}`},
		{"$.source", `"aws.ec2"`},
		{"$.detail.state", `"running"`},
		{"$.detail.count", `3`},
		{"$.detail.list[0]", `"a"`},
		{"$.detail.list[1].k", `"v"`},
		{"$.detail['odd-key']", `1`},
		{"$['detail']['state']", `"running"`},
		{"$.resources", `[]`},
		{"$.nope", ``},
		{"$.detail.list[5]", ``},
		{"$.source.deeper", ``},
		{"detail", ``},
		{"$.detail.list[x]", ``},
	}
	for _, c := range cases {
		got, ok := JSONPath(doc, c.path)
		if c.want == "" {
			if ok {
				t.Errorf("JSONPath(%q) = %v, want not found", c.path, got)
			}
			continue
		}
		b, _ := json.Marshal(got)
		if !ok || string(b) != c.want {
			t.Errorf("JSONPath(%q) = %s (%v), want %s", c.path, b, ok, c.want)
		}
	}
}

func TestValidPath(t *testing.T) {
	for p, want := range map[string]bool{
		"$": true, "$.a": true, "$.a.b[0]": true, "$['a-b']": true, "$.a-b": true,
		"a": false, "$.": false, "$.a[": false, "$a": false, "$.a b": false,
	} {
		if got := ValidPath(p); got != want {
			t.Errorf("ValidPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestTransform(t *testing.T) {
	event := mustDecode(t, `{"source":"aws.ec2","detail":{"state":"running","count":3,"quote":"say \"hi\"","obj":{"a":1},"list":[1,2]}}`)
	paths := map[string]string{
		"state": "$.detail.state", "count": "$.detail.count", "obj": "$.detail.obj", "list": "$.detail.list",
		"quote": "$.detail.quote", "missing": "$.detail.nope", "src": "$.source",
	}
	reserved := map[string]any{"aws.events.rule-name": "my-rule", "aws.events.rule-arn": "arn:aws:events:us-east-1:000000000000:rule/my-rule", "aws.events.event": event}
	cases := []struct {
		name, template, want string
	}{
		{"plain text", "Instance is <state> (<count>)", "Instance is running (3)"},
		{"plain text takes objects as json", "obj=<obj> list=<list>", `obj={"a":1} list=[1,2]`},
		{"json inside quotes", `{"state":"<state>","n":"<count>"}`, `{"state":"running","n":"3"}`},
		{"json outside quotes quotes a string", `{"state":<state>,"n":<count>}`, `{"state":"running","n":3}`},
		{"json object and list values", `{"o":<obj>,"l":<list>}`, `{"o":{"a":1},"l":[1,2]}`},
		{"json escapes inside quotes", `{"q":"<quote>"}`, `{"q":"say \"hi\""}`},
		{"json escapes outside quotes", `{"q":<quote>}`, `{"q":"say \"hi\""}`},
		{"a missing path is null in json", `{"m":<missing>,"s":"<missing>"}`, `{"m":null,"s":""}`},
		{"a missing path is empty in text", "x<missing>y", "xy"},
		{"reserved names", `{"rule":"<aws.events.rule-name>","arn":<aws.events.rule-arn>}`, `{"rule":"my-rule","arn":"arn:aws:events:us-east-1:000000000000:rule/my-rule"}`},
		{"the whole event", `{"e":<aws.events.event>}`, `{"e":{"detail":{"count":3,"list":[1,2],"obj":{"a":1},"quote":"say \"hi\"","state":"running"},"source":"aws.ec2"}}`},
		{"unknown placeholders stay", `{"a":"<unknown>"}`, `{"a":"<unknown>"}`},
		{"a lone angle bracket", `{"a":"1 < 2","b":"<state>"}`, `{"a":"1 < 2","b":"running"}`},
		{"the same variable twice", "<src> <src>", "aws.ec2 aws.ec2"},
		{"quoted text template", `"<state> now"`, `"running now"`},
		{"escaped quote before a placeholder", `{"a":"x\"<state>"}`, `{"a":"x\"running"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Transform(paths, c.template, event, reserved)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("Transform(%s) = %s, want %s", c.template, got, c.want)
			}
		})
	}
}
