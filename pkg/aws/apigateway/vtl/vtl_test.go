package vtl

import (
	"errors"
	"strings"
	"testing"
)

func env() map[string]any {
	return Env(Request{
		Body:   `{"name":"Ada","age":36,"tags":["a","b"],"nested":{"k":"v"},"items":[{"id":1},{"id":2}]}`,
		Path:   map[string]string{"id": "7"},
		Query:  map[string]string{"q": "go"},
		Header: map[string]string{"Content-Type": "application/json", "X-Trace": "t1"},
	}, map[string]any{
		"httpMethod": "POST", "requestId": "r-1",
		"authorizer": map[string]any{"principalId": "ada"},
		"identity":   map[string]any{"sourceIp": "127.0.0.1"},
	}, map[string]string{"stage": "prod", "my-var": "dash"})
}

func TestRender(t *testing.T) {
	for _, tc := range []struct{ name, tmpl, want string }{
		{"text only", `plain {"a": 1}`, `plain {"a": 1}`},
		{"json whole body", `$input.json('$')`, `{"name":"Ada","age":36,"tags":["a","b"],"nested":{"k":"v"},"items":[{"id":1},{"id":2}]}`},
		{"json string", `{"n": $input.json('$.name')}`, `{"n": "Ada"}`},
		{"json number", `$input.json('$.age')`, `36`},
		{"json array", `$input.json('$.tags')`, `["a","b"]`},
		{"json index and key", `$input.json('$.items[1].id') $input.json("$['nested']['k']")`, `2 "v"`},
		{"json wildcard", `$input.json('$.items[*].id')`, `[1,2]`},
		{"json missing", `[$input.json('$.nope')]`, `[]`},
		{"path value", `$input.path('$.name')`, `Ada`},
		{"path number prints as integer", `$input.path('$.age')`, `36`},
		{"path object prints as a map", `$input.path('$.nested')`, `{k=v}`},
		{"path list prints as a list", `$input.path('$.tags')`, `[a, b]`},
		{"body", `$input.body`, `{"name":"Ada","age":36,"tags":["a","b"],"nested":{"k":"v"},"items":[{"id":1},{"id":2}]}`},
		{"params by name", `$input.params('id') $input.params('q') $input.params('x-trace')`, `7 go t1`},
		{"params map", `$input.params().header.get('X-Trace') $input.params().path.id $input.params().querystring.q`, `t1 7 go`},
		{"context", `$context.httpMethod $context.authorizer.principalId $context.identity.sourceIp`, `POST ada 127.0.0.1`},
		{"context missing prints empty", `[$context.authorizer.nope]`, `[]`},
		{"stage variables", `$stageVariables.stage $stageVariables['my-var']`, `prod dash`},
		{"braced and quiet refs", `${stageVariables.stage}x $!{stageVariables.nope}y $!nothing`, `prodx y `},
		{"undefined variable prints its text", `$nothing`, `$nothing`},
		{"set and use", `#set($x = 5)#set($y = $x + 2)$y`, `7`},
		{"set from input", "#set($inputRoot = $input.path('$'))\n$inputRoot.name", `Ada`},
		{"string concat", `#set($s = "hi " + $input.path('$.name'))$s`, `hi Ada`},
		{"interpolated string", `#set($s = "id=$input.params('id')")$s`, `id=7`},
		{"single quote string has no interpolation", `#set($s = 'id=$x')$s`, `id=$x`},
		{"if true", `#if($input.path('$.age') > 30)old#{else}young#end`, `old`},
		{"if else", `#if($input.path('$.age') < 30)young#else old#end`, ` old`},
		{"elseif", `#set($n = 2)#if($n == 1)one#elseif($n == 2)two#else many#end`, `two`},
		{"and or not", `#if(!($context.httpMethod == 'GET') && ($stageVariables.stage == 'prod' || false))yes#end`, `yes`},
		{"string equals", `#if($context.httpMethod == "POST")p#end`, `p`},
		{"undefined is false", `#if($nothing)a#else b#end`, ` b`},
		{"null check", `#if($input.path('$.nope'))a#else b#end`, ` b`},
		{"foreach with hasNext", `[#foreach($i in $input.path('$.items'))$i.id#if($foreach.hasNext),#end#end]`, `[1,2]`},
		{"foreach index and count", `#foreach($t in $input.path('$.tags'))$foreach.index:$foreach.count:$t #end`, `0:1:a 1:2:b `},
		{"foreach over a range", `#foreach($i in [1..3])$i#end`, `123`},
		{"foreach over a list literal", `#foreach($i in ["x","y"])$i#end`, `xy`},
		{"foreach json build", "{\n#foreach($k in $input.path('$.nested').keySet())\"$k\": \"$input.path('$.nested').get($k)\"#end\n}", "{\n\"k\": \"v\"}"},
		{"newline after a directive is swallowed", "#set($a = 1)\nx#if(true)\ny#end\nz", "xyz"},
		{"line comment", "a## hidden\nb", "ab"},
		{"block comment", "a#* hidden *#b", "ab"},
		{"hash that is not a directive", `a #1 and #hashtag`, `a #1 and #hashtag`},
		{"dollar that is not a reference", `cost: $5 and $`, `cost: $5 and $`},
		{"escapeJavaScript", `$util.escapeJavaScript('it''s "q" a/b\é')`, `it\'s \"q\" a\/b\\\u00E9`},
		{"parseJson", `#set($o = $util.parseJson('{"a":[1,2,{"b":"c"}]}'))$o.a.get(2).b $o.a.size()`, `c 3`},
		{"urlEncode", `$util.urlEncode("a b&c=d/é")`, `a+b%26c%3Dd%2F%C3%A9`},
		{"urlDecode", `$util.urlDecode("a+b%26c")`, `a b&c`},
		{"base64", `$util.base64Encode("hello?") $util.base64Decode("aGVsbG8/")`, `aGVsbG8/ hello?`},
		{"string methods", `$context.httpMethod.toLowerCase() $context.httpMethod.length() $context.httpMethod.contains("OS")`, `post 4 true`},
		{"map literal and put", `#set($m = {"a": 1})$m.put("b", 2)$m.size() $m.get("b")`, `2 2`},
		{"arithmetic", `#set($a = 7)#set($d = $a / 2)$d #set($e = $a % 4)$e #set($f = $a * 3)$f #set($g = $a - 10)$g`, `3 3 21 -3`},
		{"comparison of mixed types is false", `#if("a" < 1)t#else f#end`, ` f`},
		{"list get and size", `$input.path('$.tags').get(1) $input.path('$.tags').size()`, `b 2`},
		{"index into list", `$input.path('$.tags')[0]`, `a`},
		{"foreach restores outer foreach", `#foreach($a in [1,2])#foreach($b in [1])$foreach.count#end$foreach.count #end`, `11 12 `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Render(tc.tmpl, env())
			if err != nil {
				t.Fatalf("Render(%q): %v", tc.tmpl, err)
			}
			if got != tc.want {
				t.Errorf("Render(%q)\n got %q\nwant %q", tc.tmpl, got, tc.want)
			}
		})
	}
}

func TestRenderRejectsWhatItCannotRun(t *testing.T) {
	for _, tc := range []struct{ name, tmpl, want string }{
		{"macro", `#macro(m)x#end`, "#macro"},
		{"parse", `#parse("x")`, "#parse"},
		{"evaluate", `#evaluate("x")`, "#evaluate"},
		{"util method", `$util.hmac("x")`, "$util.hmac()"},
		{"input method", `$input.bodyJson()`, "$input.bodyJson()"},
		{"string method", `"x".bogus()`, ""},
		{"recursive jsonpath", `$input.json('$..id')`, "recursive descent"},
		{"filter jsonpath", `$input.json('$.items[?(@.id==1)]')`, "$.items"},
		{"missing end", `#if(true)x`, "#end"},
		{"stray end", `x#end`, "stray #end"},
		{"unclosed paren", `#set($a = (1)`, ""},
		{"body is not json", `$input.json('$.a')`, "isn't JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := env()
			if tc.name == "body is not json" {
				vars = Env(Request{Body: "not json"}, nil, nil)
			}
			tmpl := tc.tmpl
			if tc.name == "string method" {
				tmpl = `$context.httpMethod.bogus()`
			}
			_, err := Render(tmpl, vars)
			if err == nil {
				t.Fatalf("Render(%q) succeeded", tmpl)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q lacks %q", err, tc.want)
			}
		})
	}
	var u *UnsupportedError
	_, err := Render(`#macro(m)x#end`, nil)
	if !errors.As(err, &u) {
		t.Errorf("a directive outside the subset gives %T, want *UnsupportedError", err)
	}
}

func TestJSONPath(t *testing.T) {
	root := map[string]any{"a": []any{map[string]any{"b": 1.0}, map[string]any{"b": 2.0}}, "c": "d"}
	for _, tc := range []struct {
		path  string
		want  any
		found bool
	}{
		{"$", root, true},
		{"$.c", "d", true},
		{"$['c']", "d", true},
		{"$.a[0].b", 1.0, true},
		{"$.a[5]", nil, false},
		{"$.x.y", nil, false},
		{"$.a[*].b", []any{1.0, 2.0}, true},
		{"$.a.*", []any{map[string]any{"b": 1.0}, map[string]any{"b": 2.0}}, true},
	} {
		got, found, err := JSONPath(root, tc.path)
		if err != nil {
			t.Errorf("%s: %v", tc.path, err)
			continue
		}
		if found != tc.found || Format(got) != Format(tc.want) {
			t.Errorf("%s = %v, %v; want %v, %v", tc.path, got, found, tc.want, tc.found)
		}
	}
}
