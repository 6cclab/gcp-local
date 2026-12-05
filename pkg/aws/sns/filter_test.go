package sns

import "testing"

func str(v string) Attribute { return Attribute{Type: "String", Value: v} }
func num(v string) Attribute { return Attribute{Type: "Number", Value: v} }
func arr(v string) Attribute { return Attribute{Type: "String.Array", Value: v} }

func TestMatchAttributes(t *testing.T) {
	type A = map[string]Attribute
	tests := []struct {
		name   string
		policy string
		attrs  A
		want   bool
	}{
		{"empty policy", `{}`, A{}, true},
		{"exact string", `{"store":["example_corp"]}`, A{"store": str("example_corp")}, true},
		{"exact string miss", `{"store":["example_corp"]}`, A{"store": str("other")}, false},
		{"one of several", `{"store":["a","b"]}`, A{"store": str("b")}, true},
		{"missing attribute", `{"store":["a"]}`, A{}, false},
		{"all keys required", `{"a":["x"],"b":["y"]}`, A{"a": str("x")}, false},
		{"all keys present", `{"a":["x"],"b":["y"]}`, A{"a": str("x"), "b": str("y")}, true},
		{"string array any element", `{"interests":["rugby"]}`, A{"interests": arr(`["soccer","rugby"]`)}, true},
		{"string array no element", `{"interests":["tennis"]}`, A{"interests": arr(`["soccer","rugby"]`)}, false},
		{"string array with number", `{"n":[3]}`, A{"n": arr(`[1,3]`)}, true},
		{"number literal", `{"price":[100]}`, A{"price": num("100")}, true},
		{"number literal float", `{"price":[100]}`, A{"price": num("100.0")}, true},
		{"number literal doesn't match a string attribute", `{"price":[100]}`, A{"price": str("100")}, false},
		{"string literal doesn't match a number attribute", `{"price":["100"]}`, A{"price": num("100")}, false},
		{"bool matches a string attribute", `{"ok":[true]}`, A{"ok": str("true")}, true},
		{"bool miss", `{"ok":[true]}`, A{"ok": str("false")}, false},
		{"prefix", `{"event":[{"prefix":"order_"}]}`, A{"event": str("order_created")}, true},
		{"prefix miss", `{"event":[{"prefix":"order_"}]}`, A{"event": str("refund_created")}, false},
		{"prefix on a number", `{"n":[{"prefix":"1"}]}`, A{"n": num("10")}, false},
		{"suffix", `{"file":[{"suffix":".png"}]}`, A{"file": str("a.png")}, true},
		{"suffix miss", `{"file":[{"suffix":".png"}]}`, A{"file": str("a.jpg")}, false},
		{"equals-ignore-case", `{"c":[{"equals-ignore-case":"RED"}]}`, A{"c": str("rEd")}, true},
		{"equals-ignore-case miss", `{"c":[{"equals-ignore-case":"RED"}]}`, A{"c": str("blue")}, false},
		{"anything-but string", `{"s":[{"anything-but":"a"}]}`, A{"s": str("b")}, true},
		{"anything-but string hit", `{"s":[{"anything-but":"a"}]}`, A{"s": str("a")}, false},
		{"anything-but list", `{"s":[{"anything-but":["a","b"]}]}`, A{"s": str("c")}, true},
		{"anything-but list hit", `{"s":[{"anything-but":["a","b"]}]}`, A{"s": str("b")}, false},
		{"anything-but number", `{"n":[{"anything-but":[1,2]}]}`, A{"n": num("3")}, true},
		{"anything-but number hit", `{"n":[{"anything-but":[1,2]}]}`, A{"n": num("2")}, false},
		{"anything-but prefix", `{"s":[{"anything-but":{"prefix":"tmp-"}}]}`, A{"s": str("prod-1")}, true},
		{"anything-but prefix hit", `{"s":[{"anything-but":{"prefix":"tmp-"}}]}`, A{"s": str("tmp-1")}, false},
		{"anything-but suffix hit", `{"s":[{"anything-but":{"suffix":".tmp"}}]}`, A{"s": str("a.tmp")}, false},
		{"anything-but needs the attribute", `{"s":[{"anything-but":"a"}]}`, A{}, false},
		{"anything-but on an array", `{"s":[{"anything-but":"a"}]}`, A{"s": arr(`["a","b"]`)}, false},
		{"numeric equals", `{"n":[{"numeric":["=",5]}]}`, A{"n": num("5")}, true},
		{"numeric greater", `{"n":[{"numeric":[">",5]}]}`, A{"n": num("5.1")}, true},
		{"numeric greater miss", `{"n":[{"numeric":[">",5]}]}`, A{"n": num("5")}, false},
		{"numeric >=", `{"n":[{"numeric":[">=",5]}]}`, A{"n": num("5")}, true},
		{"numeric <", `{"n":[{"numeric":["<",5]}]}`, A{"n": num("4")}, true},
		{"numeric <=", `{"n":[{"numeric":["<=",5]}]}`, A{"n": num("5.5")}, false},
		{"numeric range in", `{"n":[{"numeric":[">",0,"<=",5]}]}`, A{"n": num("5")}, true},
		{"numeric range out", `{"n":[{"numeric":[">",0,"<=",5]}]}`, A{"n": num("6")}, false},
		{"numeric range low edge", `{"n":[{"numeric":[">",0,"<=",5]}]}`, A{"n": num("0")}, false},
		{"numeric on a string attribute", `{"n":[{"numeric":[">",0]}]}`, A{"n": str("5")}, false},
		{"numeric negative", `{"n":[{"numeric":["<",-1]}]}`, A{"n": num("-2")}, true},
		{"exists true", `{"a":[{"exists":true}]}`, A{"a": str("x")}, true},
		{"exists true miss", `{"a":[{"exists":true}]}`, A{}, false},
		{"exists false", `{"a":[{"exists":false}]}`, A{}, true},
		{"exists false miss", `{"a":[{"exists":false}]}`, A{"a": str("x")}, false},
		{"exists on binary", `{"a":[{"exists":true}]}`, A{"a": {Type: "Binary", Value: "AQI="}}, true},
		{"cidr in", `{"ip":[{"cidr":"10.0.0.0/24"}]}`, A{"ip": str("10.0.0.7")}, true},
		{"cidr out", `{"ip":[{"cidr":"10.0.0.0/24"}]}`, A{"ip": str("10.0.1.7")}, false},
		{"cidr v6", `{"ip":[{"cidr":"2001:db8::/32"}]}`, A{"ip": str("2001:db8::1")}, true},
		{"cidr not an address", `{"ip":[{"cidr":"10.0.0.0/24"}]}`, A{"ip": str("host")}, false},
		{"cidr single address", `{"ip":[{"cidr":"10.0.0.1"}]}`, A{"ip": str("10.0.0.1")}, true},
		{"or first branch", `{"$or":[{"a":["x"]},{"b":["y"]}]}`, A{"a": str("x")}, true},
		{"or second branch", `{"$or":[{"a":["x"]},{"b":["y"]}]}`, A{"b": str("y")}, true},
		{"or none", `{"$or":[{"a":["x"]},{"b":["y"]}]}`, A{"a": str("z")}, false},
		{"or with another key", `{"c":["1"],"$or":[{"a":["x"]},{"b":["y"]}]}`, A{"a": str("x")}, false},
		{"or with another key hit", `{"c":["1"],"$or":[{"a":["x"]},{"b":["y"]}]}`, A{"a": str("x"), "c": str("1")}, true},
		{"mixed conditions", `{"a":["x",{"prefix":"p"},{"numeric":[">",1]}]}`, A{"a": str("pq")}, true},
	}
	for _, tt := range tests {
		got, err := MatchFilterPolicy(tt.policy, ScopeAttributes, tt.attrs, "")
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if got != tt.want {
			t.Errorf("%s: policy %s over %v = %v, want %v", tt.name, tt.policy, tt.attrs, got, tt.want)
		}
	}
}

func TestMatchBody(t *testing.T) {
	tests := []struct {
		name   string
		policy string
		body   string
		want   bool
	}{
		{"exact", `{"event":["created"]}`, `{"event":"created"}`, true},
		{"exact miss", `{"event":["created"]}`, `{"event":"deleted"}`, false},
		{"missing key", `{"event":["created"]}`, `{"other":"created"}`, false},
		{"nested", `{"order":{"status":["paid"]}}`, `{"order":{"status":"paid"}}`, true},
		{"nested miss", `{"order":{"status":["paid"]}}`, `{"order":{"status":"open"}}`, false},
		{"nested missing parent", `{"order":{"status":["paid"]}}`, `{"status":"paid"}`, false},
		{"deeply nested", `{"a":{"b":{"c":[1]}}}`, `{"a":{"b":{"c":1}}}`, true},
		{"nested in array of objects", `{"items":{"sku":["x"]}}`, `{"items":[{"sku":"y"},{"sku":"x"}]}`, true},
		{"array value any", `{"tags":["b"]}`, `{"tags":["a","b"]}`, true},
		{"array value none", `{"tags":["c"]}`, `{"tags":["a","b"]}`, false},
		{"number", `{"n":[5]}`, `{"n":5}`, true},
		{"number vs string in body", `{"n":[5]}`, `{"n":"5"}`, false},
		{"bool", `{"ok":[true]}`, `{"ok":true}`, true},
		{"bool miss", `{"ok":[true]}`, `{"ok":false}`, false},
		{"null", `{"x":[null]}`, `{"x":null}`, true},
		{"null vs missing", `{"x":[null]}`, `{}`, false},
		{"prefix", `{"id":[{"prefix":"ord-"}]}`, `{"id":"ord-7"}`, true},
		{"numeric range", `{"n":[{"numeric":[">=",1,"<",10]}]}`, `{"n":9.5}`, true},
		{"numeric range out", `{"n":[{"numeric":[">=",1,"<",10]}]}`, `{"n":10}`, false},
		{"anything-but", `{"s":[{"anything-but":["x"]}]}`, `{"s":"y"}`, true},
		{"anything-but hit", `{"s":[{"anything-but":["x"]}]}`, `{"s":"x"}`, false},
		{"exists", `{"a":[{"exists":true}]}`, `{"a":null}`, true},
		{"not exists", `{"a":[{"exists":false}]}`, `{"b":1}`, true},
		{"nested exists false", `{"o":{"a":[{"exists":false}]}}`, `{"o":{"b":1}}`, true},
		{"or", `{"$or":[{"a":[1]},{"b":[2]}]}`, `{"b":2}`, true},
		{"or nested", `{"o":{"$or":[{"a":[1]},{"b":[2]}]}}`, `{"o":{"a":1}}`, true},
		{"or none", `{"$or":[{"a":[1]},{"b":[2]}]}`, `{"c":2}`, false},
		{"cidr", `{"ip":[{"cidr":"192.168.0.0/16"}]}`, `{"ip":"192.168.5.5"}`, true},
		{"body isn't JSON", `{"a":["x"]}`, `plain text`, false},
		{"body isn't an object", `{"a":["x"]}`, `["x"]`, false},
		{"empty policy on text", `{}`, `plain text`, true},
		{"equals-ignore-case", `{"s":[{"equals-ignore-case":"ABC"}]}`, `{"s":"abc"}`, true},
		{"suffix", `{"s":[{"suffix":"z"}]}`, `{"s":"abz"}`, true},
	}
	for _, tt := range tests {
		got, err := MatchFilterPolicy(tt.policy, ScopeBody, nil, tt.body)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if got != tt.want {
			t.Errorf("%s: policy %s over %s = %v, want %v", tt.name, tt.policy, tt.body, got, tt.want)
		}
	}
}

func TestValidateFilterPolicy(t *testing.T) {
	valid := []struct{ policy, scope string }{
		{`{}`, ScopeAttributes},
		{`{"a":["x",1,true,null]}`, ScopeAttributes},
		{`{"a":[{"prefix":"p"},{"suffix":"s"},{"equals-ignore-case":"e"},{"exists":true},{"cidr":"10.0.0.0/8"}]}`, ScopeAttributes},
		{`{"a":[{"numeric":[">",1,"<=",9]}]}`, ScopeAttributes},
		{`{"a":[{"anything-but":["x","y"]},{"anything-but":1},{"anything-but":{"prefix":"p"}}]}`, ScopeAttributes},
		{`{"$or":[{"a":["x"]},{"b":["y"]}]}`, ScopeAttributes},
		{`{"a":{"b":["x"]}}`, ScopeBody},
		{`{"a":{"$or":[{"b":["x"]},{"c":[1]}]}}`, ScopeBody},
	}
	for _, v := range valid {
		if err := ValidateFilterPolicy(v.policy, v.scope); err != nil {
			t.Errorf("%s (%s) rejected: %v", v.policy, v.scope, err)
		}
	}
	invalid := []struct{ name, policy, scope string }{
		{"not JSON", `nope`, ScopeAttributes},
		{"array policy", `[]`, ScopeAttributes},
		{"value isn't an array", `{"a":"x"}`, ScopeAttributes},
		{"empty array", `{"a":[]}`, ScopeAttributes},
		{"nested under attributes scope", `{"a":{"b":["x"]}}`, ScopeAttributes},
		{"unknown operator", `{"a":[{"contains":"x"}]}`, ScopeAttributes},
		{"two operators", `{"a":[{"prefix":"x","suffix":"y"}]}`, ScopeAttributes},
		{"prefix number", `{"a":[{"prefix":1}]}`, ScopeAttributes},
		{"exists string", `{"a":[{"exists":"yes"}]}`, ScopeAttributes},
		{"bad cidr", `{"a":[{"cidr":"nope"}]}`, ScopeAttributes},
		{"numeric odd", `{"a":[{"numeric":[">"]}]}`, ScopeAttributes},
		{"numeric bad operator", `{"a":[{"numeric":["!=",1]}]}`, ScopeAttributes},
		{"numeric string", `{"a":[{"numeric":[">","1"]}]}`, ScopeAttributes},
		{"numeric wrong range order", `{"a":[{"numeric":["<",9,">",1]}]}`, ScopeAttributes},
		{"numeric inverted bounds", `{"a":[{"numeric":[">",9,"<",1]}]}`, ScopeAttributes},
		{"anything-but empty list", `{"a":[{"anything-but":[]}]}`, ScopeAttributes},
		{"anything-but bool", `{"a":[{"anything-but":[true]}]}`, ScopeAttributes},
		{"anything-but cidr", `{"a":[{"anything-but":{"cidr":"10.0.0.0/8"}}]}`, ScopeAttributes},
		{"$or not an array", `{"$or":{"a":["x"]}}`, ScopeAttributes},
		{"$or of non-objects", `{"$or":["x"]}`, ScopeAttributes},
		{"array in array", `{"a":[["x"]]}`, ScopeAttributes},
	}
	for _, v := range invalid {
		if err := ValidateFilterPolicy(v.policy, v.scope); err == nil {
			t.Errorf("%s: %s was accepted", v.name, v.policy)
		}
	}
}
