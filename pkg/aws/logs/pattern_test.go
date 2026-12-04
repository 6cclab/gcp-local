package logs

import "testing"

func TestPatternMatch(t *testing.T) {
	const (
		access  = `127.0.0.1 - frank [10/Oct/2000:13:55:36 -0700] "GET /apache_pb.gif HTTP/1.0" 200 2326`
		access4 = `10.0.0.9 - bob [10/Oct/2000:13:55:37 -0700] "POST /login HTTP/1.1" 404 12`
		access5 = `10.0.0.9 - bob [10/Oct/2000:13:55:38 -0700] "POST /login HTTP/1.1" 503 12`
		js      = `{"level":"error","code":500,"user":{"name":"ann","tags":["a","b"]},"ok":false,"none":null,"items":[{"id":1},{"id":7}]}`
	)
	cases := []struct {
		name, pattern, msg string
		want               bool
	}{
		// terms
		{"empty matches all", "", "anything", true},
		{"term", "ERROR", "2026 ERROR disk full", true},
		{"term is case sensitive", "ERROR", "error disk full", false},
		{"term matches whole words", "ERR", "ERROR disk full", false},
		{"term next to punctuation", "ERROR", "[ERROR]: disk full", true},
		{"term after dot", "Exception", "java.lang.Exception: boom", true},
		{"term inside a longer word", "Exception", "NullPointerException", false},
		{"two terms are both required", "ERROR disk", "ERROR disk full", true},
		{"two terms, one missing", "ERROR memory", "ERROR disk full", false},
		{"terms in any order", "disk ERROR", "ERROR disk full", true},
		{"quoted phrase", `"disk full"`, "ERROR disk full", true},
		{"quoted phrase wrong order", `"full disk"`, "ERROR disk full", false},
		{"quoted phrase with punctuation", `"a.b=c"`, "x a.b=c y", true},
		{"exclusion", "ERROR -debug", "ERROR disk full", true},
		{"exclusion hit", "ERROR -disk", "ERROR disk full", false},
		{"exclusion only", "-debug", "ERROR disk full", true},
		{"exclusion of phrase", `-"disk full"`, "ERROR disk full", false},
		{"or first", "?ERROR ?WARN", "ERROR x", true},
		{"or second", "?ERROR ?WARN", "WARN x", true},
		{"or none", "?ERROR ?WARN", "INFO x", false},
		{"or with required", "?ERROR ?WARN disk", "WARN disk", true},
		{"or with required missing", "?ERROR ?WARN disk", "WARN memory", false},
		{"or with exclusion", "?ERROR ?WARN -disk", "WARN disk", false},
		{"or with phrase", `?"disk full" ?"no space"`, "no space left", true},
		{"regex term", "%ERR[0-9]+%", "failed with ERR42 today", true},
		{"regex term miss", "%ERR[0-9]+%", "failed with ERR today", false},
		{"excluded regex", "-%ERR[0-9]+%", "failed with ERR42", false},

		// JSON
		{"json string equal", `{ $.level = "error" }`, js, true},
		{"json string not equal", `{ $.level != "error" }`, js, false},
		{"json string not equal other", `{ $.level != "info" }`, js, true},
		{"json number gt", `{ $.code > 400 }`, js, true},
		{"json number lt", `{ $.code < 400 }`, js, false},
		{"json number gte", `{ $.code >= 500 }`, js, true},
		{"json number lte", `{ $.code <= 499 }`, js, false},
		{"json number eq", `{ $.code = 500 }`, js, true},
		{"json number ne", `{ $.code != 500 }`, js, false},
		{"json and", `{ $.level = "error" && $.code > 400 }`, js, true},
		{"json and false", `{ $.level = "error" && $.code > 600 }`, js, false},
		{"json or", `{ $.level = "info" || $.code > 400 }`, js, true},
		{"json or false", `{ $.level = "info" || $.code > 600 }`, js, false},
		{"json parens", `{ ($.level = "info" || $.code > 400) && $.ok IS FALSE }`, js, true},
		{"json and binds tighter than or", `{ $.level = "error" || $.level = "x" && $.code = 1 }`, js, true},
		{"json nested", `{ $.user.name = "ann" }`, js, true},
		{"json array index", `{ $.user.tags[1] = "b" }`, js, true},
		{"json array index out of range", `{ $.user.tags[2] = "b" }`, js, false},
		{"json array star", `{ $.user.tags[*] = "b" }`, js, true},
		{"json array star miss", `{ $.user.tags[*] = "z" }`, js, false},
		{"json array of objects", `{ $.items[*].id > 5 }`, js, true},
		{"json wildcard", `{ $.user.name = "a*" }`, js, true},
		{"json wildcard middle", `{ $.level = "e*r" }`, js, true},
		{"json wildcard miss", `{ $.level = "x*" }`, js, false},
		{"json regex", `{ $.level = %^err% }`, js, true},
		{"json regex not", `{ $.level != %^err% }`, js, false},
		{"json exists", `{ $.code EXISTS }`, js, true},
		{"json exists miss", `{ $.nope EXISTS }`, js, false},
		{"json not exists", `{ $.nope NOT EXISTS }`, js, true},
		{"json not exists hit", `{ $.code NOT EXISTS }`, js, false},
		{"json is null", `{ $.none IS NULL }`, js, true},
		{"json is null on missing", `{ $.nope IS NULL }`, js, false},
		{"json is false", `{ $.ok IS FALSE }`, js, true},
		{"json is true", `{ $.ok IS TRUE }`, js, false},
		{"json in", `{ $.level IN ["warn", "error"] }`, js, true},
		{"json in miss", `{ $.level IN ["warn", "info"] }`, js, false},
		{"json not in", `{ $.level NOT IN ["warn", "info"] }`, js, true},
		{"json in numbers", `{ $.code IN [404, 500] }`, js, true},
		{"json string vs number does not match", `{ $.level = 5 }`, js, false},
		{"json number vs string does not match", `{ $.code = "500" }`, js, false},
		{"json missing property never equals", `{ $.nope != "x" }`, js, false},
		{"json not json", `{ $.level = "error" }`, "level=error", false},
		{"json quoted key", `{ $["level"] = "error" }`, js, true},
		{"json float", `{ $.v > 1.5 }`, `{"v":1.75}`, true},
		{"json negative", `{ $.v < -1 }`, `{"v":-2}`, true},
		{"json root array", `{ $[1] = "b" }`, `["a","b"]`, true},

		// space-delimited
		{"delimited names only", `[ip, user, name, ts, req, status, size]`, access, true},
		{"delimited wrong count", `[ip, user, name]`, access, false},
		{"delimited ellipsis rest", `[ip, user, ...]`, access, true},
		{"delimited ellipsis too short", `[a, b, c, d, e, f, g, h, ...]`, access, false},
		{"delimited numeric", `[ip, user, name, ts, req, status = 200, size]`, access, true},
		{"delimited numeric ne", `[ip, user, name, ts, req, status != 200, size]`, access, false},
		{"delimited numeric gte", `[ip, user, name, ts, req, status >= 400, size]`, access4, true},
		{"delimited numeric gte miss", `[ip, user, name, ts, req, status >= 400, size]`, access, false},
		{"delimited ellipsis then condition", `[..., status >= 400, size]`, access4, true},
		{"delimited ellipsis then condition miss", `[..., status >= 400, size]`, access, false},
		{"delimited condition before ellipsis", `[ip = 10.*, ...]`, access4, true},
		{"delimited wildcard", `[ip, user, name = b*, ...]`, access4, true},
		{"delimited wildcard miss", `[ip, user, name = f*, ...]`, access4, false},
		{"delimited or on one field", `[..., status = 404 || status = 503, size]`, access5, true},
		{"delimited or on one field miss", `[..., status = 404 || status = 503, size]`, access, false},
		{"delimited and on one field", `[..., status >= 400 && status < 500, size]`, access5, false},
		{"delimited and on one field hit", `[..., status >= 400 && status < 500, size]`, access4, true},
		{"delimited wildcard status", `[..., status = 5*, size]`, access5, true},
		{"delimited quoted field", `[ip, user, name, ts, req = "POST /login HTTP/1.1", ...]`, access4, true},
		{"delimited quoted field is one field", `[ip, user, name, ts, req, status, size]`, access4, true},
		{"delimited bracket field", `[ip, user, name, ts = "10/Oct/2000:13:55:37 -0700", ...]`, access4, true},
		{"delimited regex", `[ip, user, name, ts, req = %POST%, ...]`, access4, true},
		{"delimited non-numeric field against number", `[ip > 5, ...]`, access4, false},
		{"delimited string equal", `[ip, user = "-", ...]`, access4, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := ParsePattern(c.pattern)
			if err != nil {
				t.Fatalf("ParsePattern(%q): %v", c.pattern, err)
			}
			if got := p.Match(c.msg); got != c.want {
				t.Errorf("pattern %q on %q = %v, want %v", c.pattern, c.msg, got, c.want)
			}
		})
	}
}

func TestPatternErrors(t *testing.T) {
	for _, pat := range []string{
		`{ $.a = }`,
		`{ $.a = "x"`,
		`{ $.a > "x" }`,
		`{ $.a ~ 1 }`,
		`{ $.a = "x" && }`,
		`{ ($.a = 1 }`,
		`{ $.a IN "x" }`,
		`{ $.a IS MAYBE }`,
		`{ a = 1 }`,
		`{ $.a[x] = 1 }`,
		`{ $.a = %(% }`,
		`[ip, , x]`,
		`[a, ..., b, ...]`,
		`[a, b = 1 && c = 2]`,
		`[a, b > "x"]`,
		`[a, b`,
		`"unclosed`,
		`-`,
		`%(%`,
	} {
		if _, err := ParsePattern(pat); err == nil {
			t.Errorf("ParsePattern(%q) succeeded, want an error", pat)
		}
	}
}
