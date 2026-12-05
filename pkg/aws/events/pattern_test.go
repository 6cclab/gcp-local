package events

import (
	"strings"
	"testing"
)

const sampleEvent = `{
  "version": "0",
  "source": "aws.ec2",
  "detail-type": "EC2 Instance State-change Notification",
  "account": "123456789012",
  "region": "us-east-1",
  "resources": ["arn:aws:ec2:us-east-1:123456789012:instance/i-0123"],
  "detail": {
    "state": "running",
    "instance-id": "i-0123",
    "count": 5,
    "ratio": 0.25,
    "ip": "10.0.0.7",
    "ip6": "2001:db8::1",
    "tags": ["alpha", "beta"],
    "nested": {"x": 1, "y": {"z": "deep"}},
    "items": [{"id": 1, "kind": "a"}, {"id": 2, "kind": "b"}],
    "name": "Hello-World",
    "nothing": null,
    "empty": "",
    "flag": true,
    "path": "/var/log/app.log"
  }
}`

func TestPatternMatching(t *testing.T) {
	cases := []struct {
		name, pattern string
		want          bool
	}{
		{"empty pattern matches everything", `{}`, true},
		{"exact string", `{"source":["aws.ec2"]}`, true},
		{"exact string miss", `{"source":["aws.s3"]}`, false},
		{"one of several", `{"source":["aws.s3","aws.ec2"]}`, true},
		{"nested object", `{"detail":{"state":["running"]}}`, true},
		{"nested object miss", `{"detail":{"state":["stopped"]}}`, false},
		{"all keys must match", `{"source":["aws.ec2"],"detail":{"state":["stopped"]}}`, false},
		{"deeply nested", `{"detail":{"nested":{"y":{"z":["deep"]}}}}`, true},
		{"number", `{"detail":{"count":[5]}}`, true},
		{"number as float", `{"detail":{"count":[5.0]}}`, true},
		{"number is not a string", `{"detail":{"count":["5"]}}`, false},
		{"string is not a number", `{"detail":{"state":[5]}}`, false},
		{"boolean", `{"detail":{"flag":[true]}}`, true},
		{"boolean miss", `{"detail":{"flag":[false]}}`, false},
		{"null", `{"detail":{"nothing":[null]}}`, true},
		{"null is not empty string", `{"detail":{"nothing":[""]}}`, false},
		{"empty string", `{"detail":{"empty":[""]}}`, true},
		{"array field matches any element", `{"detail":{"tags":["beta"]}}`, true},
		{"array field miss", `{"detail":{"tags":["gamma"]}}`, false},
		{"top level array", `{"resources":[{"prefix":"arn:aws:ec2"}]}`, true},
		{"array of objects, any element", `{"detail":{"items":{"id":[2]}}}`, true},
		{"array of objects, one element must satisfy all keys", `{"detail":{"items":{"id":[1],"kind":["b"]}}}`, false},
		{"missing field", `{"detail":{"absent":["x"]}}`, false},
		{"missing nested parent", `{"detail":{"absent":{"x":["y"]}}}`, false},

		{"prefix", `{"detail":{"instance-id":[{"prefix":"i-01"}]}}`, true},
		{"prefix miss", `{"detail":{"instance-id":[{"prefix":"i-02"}]}}`, false},
		{"prefix ignore case", `{"detail":{"name":[{"prefix":{"equals-ignore-case":"hello"}}]}}`, true},
		{"suffix", `{"detail":{"path":[{"suffix":".log"}]}}`, true},
		{"suffix miss", `{"detail":{"path":[{"suffix":".txt"}]}}`, false},
		{"suffix ignore case", `{"detail":{"path":[{"suffix":{"equals-ignore-case":".LOG"}}]}}`, true},
		{"prefix on a number", `{"detail":{"count":[{"prefix":"5"}]}}`, false},
		{"equals ignore case", `{"detail":{"name":[{"equals-ignore-case":"hello-world"}]}}`, true},
		{"equals ignore case miss", `{"detail":{"name":[{"equals-ignore-case":"hello"}]}}`, false},
		{"wildcard middle", `{"detail":{"path":[{"wildcard":"/var/*/app.log"}]}}`, true},
		{"wildcard ends", `{"detail":{"path":[{"wildcard":"*app*"}]}}`, true},
		{"wildcard miss", `{"detail":{"path":[{"wildcard":"/var/*.txt"}]}}`, false},
		{"wildcard without star is exact", `{"detail":{"state":[{"wildcard":"running"}]}}`, true},
		{"wildcard star only", `{"detail":{"state":[{"wildcard":"*"}]}}`, true},
		{"wildcard needs the order", `{"detail":{"path":[{"wildcard":"*log*var*"}]}}`, false},
		{"wildcard escaped star", `{"detail":{"state":[{"wildcard":"run\\*ing"}]}}`, false},

		{"anything-but string", `{"detail":{"state":[{"anything-but":"stopped"}]}}`, true},
		{"anything-but string hit", `{"detail":{"state":[{"anything-but":"running"}]}}`, false},
		{"anything-but list", `{"detail":{"state":[{"anything-but":["stopped","pending"]}]}}`, true},
		{"anything-but list hit", `{"detail":{"state":[{"anything-but":["stopped","running"]}]}}`, false},
		{"anything-but number", `{"detail":{"count":[{"anything-but":4}]}}`, true},
		{"anything-but number hit", `{"detail":{"count":[{"anything-but":[4,5]}]}}`, false},
		{"anything-but prefix", `{"detail":{"state":[{"anything-but":{"prefix":"stop"}}]}}`, true},
		{"anything-but prefix hit", `{"detail":{"state":[{"anything-but":{"prefix":"run"}}]}}`, false},
		{"anything-but suffix hit", `{"detail":{"path":[{"anything-but":{"suffix":".log"}}]}}`, false},
		{"anything-but wildcard", `{"detail":{"path":[{"anything-but":{"wildcard":"/tmp/*"}}]}}`, true},
		{"anything-but on a missing field", `{"detail":{"absent":[{"anything-but":"x"}]}}`, false},
		{"anything-but on an array, some element differs", `{"detail":{"tags":[{"anything-but":"alpha"}]}}`, true},

		{"numeric gt", `{"detail":{"count":[{"numeric":[">",4]}]}}`, true},
		{"numeric gt miss", `{"detail":{"count":[{"numeric":[">",5]}]}}`, false},
		{"numeric gte", `{"detail":{"count":[{"numeric":[">=",5]}]}}`, true},
		{"numeric lt", `{"detail":{"count":[{"numeric":["<",6]}]}}`, true},
		{"numeric lte miss", `{"detail":{"count":[{"numeric":["<=",4]}]}}`, false},
		{"numeric eq", `{"detail":{"count":[{"numeric":["=",5]}]}}`, true},
		{"numeric range", `{"detail":{"count":[{"numeric":[">",0,"<=",5]}]}}`, true},
		{"numeric range miss", `{"detail":{"count":[{"numeric":[">",5,"<",10]}]}}`, false},
		{"numeric float", `{"detail":{"ratio":[{"numeric":["<",0.5]}]}}`, true},
		{"numeric on a string", `{"detail":{"state":[{"numeric":[">",0]}]}}`, false},
		{"numeric or exact", `{"detail":{"count":[1,{"numeric":[">",4]}]}}`, true},

		{"exists true", `{"detail":{"state":[{"exists":true}]}}`, true},
		{"exists true on missing", `{"detail":{"absent":[{"exists":true}]}}`, false},
		{"exists false on missing", `{"detail":{"absent":[{"exists":false}]}}`, true},
		{"exists false on present", `{"detail":{"state":[{"exists":false}]}}`, false},
		{"exists true on null", `{"detail":{"nothing":[{"exists":true}]}}`, true},
		{"exists false under a missing parent", `{"detail":{"gone":{"x":[{"exists":false}]}}}`, true},

		{"cidr v4", `{"detail":{"ip":[{"cidr":"10.0.0.0/24"}]}}`, true},
		{"cidr v4 miss", `{"detail":{"ip":[{"cidr":"10.0.1.0/24"}]}}`, false},
		{"cidr v6", `{"detail":{"ip6":[{"cidr":"2001:db8::/32"}]}}`, true},
		{"cidr on non-address", `{"detail":{"state":[{"cidr":"10.0.0.0/8"}]}}`, false},

		{"$or first", `{"$or":[{"source":["aws.ec2"]},{"source":["aws.s3"]}]}`, true},
		{"$or second", `{"$or":[{"source":["aws.s3"]},{"detail":{"state":["running"]}}]}`, true},
		{"$or none", `{"$or":[{"source":["aws.s3"]},{"detail":{"state":["stopped"]}}]}`, false},
		{"$or with sibling key", `{"source":["aws.ec2"],"$or":[{"detail":{"state":["stopped"]}},{"detail":{"count":[5]}}]}`, true},
		{"$or with sibling key miss", `{"source":["aws.s3"],"$or":[{"detail":{"count":[5]}}]}`, false},
		{"nested $or", `{"detail":{"$or":[{"state":["stopped"]},{"count":[{"numeric":[">",1]}]}]}}`, true},
		{"$or alternatives with several keys", `{"$or":[{"source":["aws.ec2"],"detail":{"state":["stopped"]}},{"source":["aws.s3"]}]}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := ParsePattern(c.pattern)
			if err != nil {
				t.Fatalf("ParsePattern: %v", err)
			}
			if got := p.MatchJSON([]byte(sampleEvent)); got != c.want {
				t.Errorf("%s on the sample event = %v, want %v", c.pattern, got, c.want)
			}
		})
	}
}

func TestPatternErrors(t *testing.T) {
	for pattern, want := range map[string]string{
		`not json`:                  `Invalid JSON`,
		`["a"]`:                     `must be a JSON object`,
		`{"source":"aws.ec2"}`:      `array of values`,
		`{"source":[]}`:             `empty arrays`,
		`{"source":[["x"]]}`:        `unsupported value`,
		`{"source":[{"prefix":5}]}`: `prefix needs`,
		`{"source":[{"nope":"x"}]}`: `unsupported operator`,
		`{"source":[{"prefix":"a","suffix":"b"}]}`: `exactly one operator`,
		`{"x":[{"numeric":["~",1]}]}`:              `isn't one of`,
		`{"x":[{"numeric":[">"]}]}`:                `numeric needs`,
		`{"x":[{"numeric":["<",1,">",0]}]}`:        `range needs`,
		`{"x":[{"exists":"yes"}]}`:                 `true or false`,
		`{"x":[{"cidr":"10.0.0.0"}]}`:              `valid CIDR`,
		`{"x":[{"anything-but":[]}]}`:              `non-empty list`,
		`{"x":[{"anything-but":null}]}`:            `strings, numbers or booleans`,
		`{"x":[{"wildcard":"a**b"}]}`:              `two * in a row`,
		`{"$or":[]}`:                               `non-empty array`,
		`{"$or":["x"]}`:                            `must be an object`,
	} {
		_, err := ParsePattern(pattern)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParsePattern(%s) error = %v, want one containing %q", pattern, err, want)
		}
	}
}
