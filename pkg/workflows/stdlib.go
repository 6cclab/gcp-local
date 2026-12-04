package workflows

// The standard library: expression helpers, sys, http, json, text, map,
// list, base64, time, math and uuid. Each function takes its arguments by
// name, as a call step passes them; an expression passes them in the order
// of params.

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

type fnDef struct {
	params []string
	fn     func(f *frame, a map[string]any) (any, error)
}

var stdlib map[string]fnDef

func isStdlib(name string) bool { _, ok := stdlib[name]; return ok }

// builtinConst resolves the retry policies and predicates.
func builtinConst(name string) (any, bool) {
	policy := func(pred string) any {
		return map[string]any{"predicate": funcRef(pred), "max_retries": int64(5),
			"backoff": map[string]any{"initial_delay": int64(1), "max_delay": int64(60), "multiplier": 1.25}}
	}
	switch name {
	case "http.default_retry":
		return policy("http.default_retry_predicate"), true
	case "http.default_retry_non_idempotent":
		return policy("http.default_retry_non_idempotent_predicate"), true
	case "http.default_retry_predicate", "http.default_retry_non_idempotent_predicate", "retry.always", "retry.never":
		return funcRef(name), true
	case "http.default_retry_predicate_non_idempotent":
		return funcRef("http.default_retry_non_idempotent_predicate"), true
	case "retry.default_backoff":
		return map[string]any{"initial_delay": int64(1), "max_delay": int64(60), "multiplier": 1.25}, true
	}
	return nil, false
}

func def(name string, params []string, fn func(f *frame, a map[string]any) (any, error)) {
	stdlib[name] = fnDef{params, fn}
}

// ---- argument helpers ----

func need(a map[string]any, fn, name string) (any, error) {
	v, ok := a[name]
	if !ok {
		return nil, newErr("TypeError", "%s needs the argument %q", fn, name)
	}
	return v, nil
}

func strArg(a map[string]any, fn, name string) (string, error) {
	v, err := need(a, fn, name)
	if err != nil {
		return "", err
	}
	switch s := v.(type) {
	case string:
		return s, nil
	case []byte:
		return string(s), nil
	}
	return "", newErr("TypeError", "%s: %q must be a string, got a %s", fn, name, typeName(v))
}

func intArg(a map[string]any, fn, name string) (int64, error) {
	v, err := need(a, fn, name)
	if err != nil {
		return 0, err
	}
	n, ok := v.(int64)
	if !ok {
		return 0, newErr("TypeError", "%s: %q must be an int, got a %s", fn, name, typeName(v))
	}
	return n, nil
}

func numArg(a map[string]any, fn, name string) (float64, error) {
	v, err := need(a, fn, name)
	if err != nil {
		return 0, err
	}
	if !isNumber(v) {
		return 0, newErr("TypeError", "%s: %q must be a number, got a %s", fn, name, typeName(v))
	}
	return toFloat(v), nil
}

func mapArg(a map[string]any, fn, name string) (map[string]any, error) {
	v, err := need(a, fn, name)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, newErr("TypeError", "%s: %q must be a map, got a %s", fn, name, typeName(v))
	}
	return m, nil
}

func listArg(a map[string]any, fn, name string) ([]any, error) {
	v, err := need(a, fn, name)
	if err != nil {
		return nil, err
	}
	l, ok := v.([]any)
	if !ok {
		return nil, newErr("TypeError", "%s: %q must be a list, got a %s", fn, name, typeName(v))
	}
	return l, nil
}

func compileRegexp(fn, expr string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, newErr("ValueError", "%s: %q isn't a valid regular expression: %s", fn, expr, err)
	}
	return re, nil
}

func init() {
	stdlib = map[string]fnDef{}

	// Expression helpers.
	def("len", []string{"value"}, func(_ *frame, a map[string]any) (any, error) {
		v, err := need(a, "len", "value")
		if err != nil {
			return nil, err
		}
		switch x := v.(type) {
		case string:
			return int64(utf8.RuneCountInString(x)), nil
		case []byte:
			return int64(len(x)), nil
		case []any:
			return int64(len(x)), nil
		case map[string]any:
			return int64(len(x)), nil
		}
		return nil, newErr("TypeError", "len needs a string, list or map, got a %s", typeName(v))
	})
	def("keys", []string{"map"}, func(_ *frame, a map[string]any) (any, error) {
		m, err := mapArg(a, "keys", "map")
		if err != nil {
			return nil, err
		}
		out := make([]any, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].(string) < out[j].(string) })
		return out, nil
	})
	def("int", []string{"value"}, func(_ *frame, a map[string]any) (any, error) {
		v, err := need(a, "int", "value")
		if err != nil {
			return nil, err
		}
		switch x := v.(type) {
		case int64:
			return x, nil
		case float64:
			return int64(x), nil
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
				return n, nil
			}
			if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
				return int64(f), nil
			}
			return nil, newErr("ValueError", "int: %q isn't a number", x)
		}
		return nil, newErr("TypeError", "int can't convert a %s", typeName(v))
	})
	def("double", []string{"value"}, func(_ *frame, a map[string]any) (any, error) {
		v, err := need(a, "double", "value")
		if err != nil {
			return nil, err
		}
		switch x := v.(type) {
		case int64:
			return float64(x), nil
		case float64:
			return x, nil
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
				return f, nil
			}
			return nil, newErr("ValueError", "double: %q isn't a number", x)
		}
		return nil, newErr("TypeError", "double can't convert a %s", typeName(v))
	})
	def("string", []string{"value"}, func(_ *frame, a map[string]any) (any, error) {
		v, err := need(a, "string", "value")
		if err != nil {
			return nil, err
		}
		return toText(v), nil
	})
	def("bool", []string{"value"}, func(_ *frame, a map[string]any) (any, error) {
		v, err := need(a, "bool", "value")
		if err != nil {
			return nil, err
		}
		switch x := v.(type) {
		case bool:
			return x, nil
		case string:
			switch strings.ToLower(x) {
			case "true":
				return true, nil
			case "false":
				return false, nil
			}
			return nil, newErr("ValueError", "bool: %q isn't true or false", x)
		}
		return nil, newErr("TypeError", "bool can't convert a %s", typeName(v))
	})
	typeOf := func(_ *frame, a map[string]any) (any, error) {
		v, err := need(a, "get_type", "value")
		if err != nil {
			return nil, err
		}
		return typeName(v), nil
	}
	def("get_type", []string{"value"}, typeOf)
	def("type", []string{"value"}, typeOf)

	// sys
	def("sys.log", []string{"data", "text", "json", "severity", "timeout"}, func(f *frame, a map[string]any) (any, error) {
		sev := "DEFAULT"
		if s, ok := a["severity"].(string); ok {
			sev = strings.ToUpper(s)
		}
		var payload any
		switch {
		case a["text"] != nil:
			payload = toText(a["text"])
		case a["json"] != nil:
			payload = copyVal(a["json"])
		case a["data"] != nil:
			if m, ok := a["data"].(map[string]any); ok {
				payload = copyVal(m)
			} else {
				payload = toText(a["data"])
			}
		default:
			return nil, newErr("TypeError", "sys.log needs data, text or json")
		}
		if f.m.env.Log != nil {
			f.m.env.Log(sev, payload)
		}
		return nil, nil
	})
	def("sys.sleep", []string{"seconds"}, func(f *frame, a map[string]any) (any, error) {
		s, err := numArg(a, "sys.sleep", "seconds")
		if err != nil {
			return nil, err
		}
		if s < 0 {
			return nil, newErr("ValueError", "sys.sleep: seconds can't be negative")
		}
		return nil, f.m.env.Sleep(f.ctx, time.Duration(s*float64(time.Second)))
	})
	def("sys.now", nil, func(f *frame, _ map[string]any) (any, error) {
		return float64(f.m.env.Now().UnixNano()) / 1e9, nil
	})
	def("sys.get_env", []string{"name", "default"}, func(f *frame, a map[string]any) (any, error) {
		name, err := strArg(a, "sys.get_env", "name")
		if err != nil {
			return nil, err
		}
		if v, ok := f.m.env.Vars[name]; ok {
			return v, nil
		}
		if d, ok := a["default"]; ok {
			return d, nil
		}
		return nil, nil
	})

	// http
	for _, m := range []string{"get", "post", "put", "patch", "delete"} {
		method := strings.ToUpper(m)
		def("http."+m, []string{"url", "timeout", "body", "headers", "query", "auth"}, func(f *frame, a map[string]any) (any, error) {
			return httpRequest(f, method, a)
		})
	}
	def("http.request", []string{"method", "url", "timeout", "body", "headers", "query", "auth"}, func(f *frame, a map[string]any) (any, error) {
		m, err := strArg(a, "http.request", "method")
		if err != nil {
			return nil, err
		}
		return httpRequest(f, strings.ToUpper(m), a)
	})
	def("http.default_retry_predicate", []string{"exception"}, func(_ *frame, a map[string]any) (any, error) {
		return retryable(a["exception"], 429, 502, 503, 504), nil
	})
	def("http.default_retry_non_idempotent_predicate", []string{"exception"}, func(_ *frame, a map[string]any) (any, error) {
		return retryable(a["exception"], 429, 503), nil
	})

	// json
	def("json.encode", []string{"data"}, func(_ *frame, a map[string]any) (any, error) {
		v, err := need(a, "json.encode", "data")
		if err != nil {
			return nil, err
		}
		b, err := encodeJSON(v)
		if err != nil {
			return nil, newErr("ValueError", "json.encode: %s", err)
		}
		return b, nil
	})
	def("json.encode_to_string", []string{"data"}, func(_ *frame, a map[string]any) (any, error) {
		v, err := need(a, "json.encode_to_string", "data")
		if err != nil {
			return nil, err
		}
		b, err := encodeJSON(v)
		if err != nil {
			return nil, newErr("ValueError", "json.encode_to_string: %s", err)
		}
		return string(b), nil
	})
	def("json.decode", []string{"data"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "json.decode", "data")
		if err != nil {
			return nil, err
		}
		v, err := decodeJSON([]byte(s))
		if err != nil {
			return nil, newErr("ValueError", "json.decode: the data isn't valid JSON: %s", err)
		}
		return v, nil
	})

	// text
	def("text.split", []string{"source", "separator"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.split", "source")
		if err != nil {
			return nil, err
		}
		sep, err := strArg(a, "text.split", "separator")
		if err != nil {
			return nil, err
		}
		var out []any
		for _, p := range strings.Split(s, sep) {
			out = append(out, p)
		}
		return out, nil
	})
	def("text.replace_all", []string{"source", "substr", "replacement"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.replace_all", "source")
		if err != nil {
			return nil, err
		}
		sub, err := strArg(a, "text.replace_all", "substr")
		if err != nil {
			return nil, err
		}
		rep, err := strArg(a, "text.replace_all", "replacement")
		if err != nil {
			return nil, err
		}
		return strings.ReplaceAll(s, sub, rep), nil
	})
	def("text.replace_all_regex", []string{"source", "regexp", "replacement"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.replace_all_regex", "source")
		if err != nil {
			return nil, err
		}
		expr, err := strArg(a, "text.replace_all_regex", "regexp")
		if err != nil {
			return nil, err
		}
		rep, err := strArg(a, "text.replace_all_regex", "replacement")
		if err != nil {
			return nil, err
		}
		re, err := compileRegexp("text.replace_all_regex", expr)
		if err != nil {
			return nil, err
		}
		return re.ReplaceAllString(s, rep), nil
	})
	def("text.find_all", []string{"source", "substr"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.find_all", "source")
		if err != nil {
			return nil, err
		}
		sub, err := strArg(a, "text.find_all", "substr")
		if err != nil {
			return nil, err
		}
		out := []any{}
		if sub == "" {
			return out, nil
		}
		for from := 0; ; {
			i := strings.Index(s[from:], sub)
			if i < 0 {
				break
			}
			out = append(out, map[string]any{"index": int64(utf8.RuneCountInString(s[:from+i])), "match": sub})
			from += i + len(sub)
		}
		return out, nil
	})
	def("text.find_all_regex", []string{"source", "regexp"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.find_all_regex", "source")
		if err != nil {
			return nil, err
		}
		expr, err := strArg(a, "text.find_all_regex", "regexp")
		if err != nil {
			return nil, err
		}
		re, err := compileRegexp("text.find_all_regex", expr)
		if err != nil {
			return nil, err
		}
		out := []any{}
		for _, loc := range re.FindAllStringIndex(s, -1) {
			out = append(out, map[string]any{"index": int64(utf8.RuneCountInString(s[:loc[0]])), "match": s[loc[0]:loc[1]]})
		}
		return out, nil
	})
	def("text.match_regex", []string{"source", "regexp"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.match_regex", "source")
		if err != nil {
			return nil, err
		}
		expr, err := strArg(a, "text.match_regex", "regexp")
		if err != nil {
			return nil, err
		}
		re, err := compileRegexp("text.match_regex", expr)
		if err != nil {
			return nil, err
		}
		return re.MatchString(s), nil
	})
	def("text.substring", []string{"source", "start", "end"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.substring", "source")
		if err != nil {
			return nil, err
		}
		start, err := intArg(a, "text.substring", "start")
		if err != nil {
			return nil, err
		}
		end, err := intArg(a, "text.substring", "end")
		if err != nil {
			return nil, err
		}
		r := []rune(s)
		if start < 0 || end < start || end > int64(len(r)) {
			return nil, newErr("ValueError", "text.substring: %d to %d is outside the string, which has %d characters", start, end, len(r))
		}
		return string(r[start:end]), nil
	})
	def("text.to_lower", []string{"source"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.to_lower", "source")
		return strings.ToLower(s), err
	})
	def("text.to_upper", []string{"source"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.to_upper", "source")
		return strings.ToUpper(s), err
	})
	def("text.url_encode", []string{"source"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.url_encode", "source")
		return url.PathEscape(s), err
	})
	def("text.url_encode_plus", []string{"source"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.url_encode_plus", "source")
		return url.QueryEscape(s), err
	})
	def("text.url_decode", []string{"source"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.url_decode", "source")
		if err != nil {
			return nil, err
		}
		d, derr := url.QueryUnescape(strings.ReplaceAll(s, "+", "%2B"))
		if derr != nil {
			return nil, newErr("ValueError", "text.url_decode: %s", derr)
		}
		return d, nil
	})
	def("text.encode", []string{"source", "charset"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.encode", "source")
		return []byte(s), err
	})
	def("text.decode", []string{"data", "charset"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "text.decode", "data")
		return s, err
	})

	// map and list
	def("map.get", []string{"map", "keys", "default"}, func(_ *frame, a map[string]any) (any, error) {
		cur, err := need(a, "map.get", "map")
		if err != nil {
			return nil, err
		}
		keys, err := need(a, "map.get", "keys")
		if err != nil {
			return nil, err
		}
		path, ok := keys.([]any)
		if !ok {
			path = []any{keys}
		}
		for _, k := range path {
			next, err := index(cur, k)
			if err != nil {
				return a["default"], nil
			}
			cur = next
		}
		return cur, nil
	})
	def("map.delete", []string{"map", "key"}, func(_ *frame, a map[string]any) (any, error) {
		m, err := mapArg(a, "map.delete", "map")
		if err != nil {
			return nil, err
		}
		k, err := strArg(a, "map.delete", "key")
		if err != nil {
			return nil, err
		}
		out := copyVal(m).(map[string]any)
		delete(out, k)
		return out, nil
	})
	def("map.merge", []string{"first", "second"}, func(_ *frame, a map[string]any) (any, error) {
		x, err := mapArg(a, "map.merge", "first")
		if err != nil {
			return nil, err
		}
		y, err := mapArg(a, "map.merge", "second")
		if err != nil {
			return nil, err
		}
		out := copyVal(x).(map[string]any)
		for k, v := range y {
			out[k] = copyVal(v)
		}
		return out, nil
	})
	def("map.merge_nested", []string{"first", "second"}, func(_ *frame, a map[string]any) (any, error) {
		x, err := mapArg(a, "map.merge_nested", "first")
		if err != nil {
			return nil, err
		}
		y, err := mapArg(a, "map.merge_nested", "second")
		if err != nil {
			return nil, err
		}
		return mergeNested(x, y), nil
	})
	def("list.concat", []string{"objects", "element"}, func(_ *frame, a map[string]any) (any, error) {
		l, err := listArg(a, "list.concat", "objects")
		if err != nil {
			return nil, err
		}
		e, err := need(a, "list.concat", "element")
		if err != nil {
			return nil, err
		}
		out := append([]any(nil), copyVal(l).([]any)...)
		if more, ok := e.([]any); ok {
			return append(out, copyVal(more).([]any)...), nil
		}
		return append(out, copyVal(e)), nil
	})
	def("list.prepend", []string{"objects", "element"}, func(_ *frame, a map[string]any) (any, error) {
		l, err := listArg(a, "list.prepend", "objects")
		if err != nil {
			return nil, err
		}
		e, err := need(a, "list.prepend", "element")
		if err != nil {
			return nil, err
		}
		return append([]any{copyVal(e)}, copyVal(l).([]any)...), nil
	})

	// base64
	def("base64.encode", []string{"data", "padding"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "base64.encode", "data")
		if err != nil {
			return nil, err
		}
		if p, ok := a["padding"].(bool); ok && !p {
			return base64.RawStdEncoding.EncodeToString([]byte(s)), nil
		}
		return base64.StdEncoding.EncodeToString([]byte(s)), nil
	})
	def("base64.decode", []string{"data", "padding"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "base64.decode", "data")
		if err != nil {
			return nil, err
		}
		s = strings.TrimRight(s, "=")
		b, derr := base64.RawStdEncoding.DecodeString(s)
		if derr != nil {
			b, derr = base64.RawURLEncoding.DecodeString(s)
		}
		if derr != nil {
			return nil, newErr("ValueError", "base64.decode: the data isn't valid base64")
		}
		return b, nil
	})

	// time
	def("time.format", []string{"seconds", "timezone"}, func(_ *frame, a map[string]any) (any, error) {
		secs, err := numArg(a, "time.format", "seconds")
		if err != nil {
			return nil, err
		}
		loc := time.UTC
		if tz, ok := a["timezone"].(string); ok {
			if loc, err = time.LoadLocation(tz); err != nil {
				return nil, newErr("ValueError", "time.format: %q isn't a time zone", tz)
			}
		}
		whole, frac := math.Modf(secs)
		return time.Unix(int64(whole), int64(frac*1e9)).In(loc).Format("2006-01-02T15:04:05.000000Z07:00"), nil
	})
	def("time.parse", []string{"value"}, func(_ *frame, a map[string]any) (any, error) {
		s, err := strArg(a, "time.parse", "value")
		if err != nil {
			return nil, err
		}
		t, perr := time.Parse(time.RFC3339Nano, s)
		if perr != nil {
			return nil, newErr("ValueError", "time.parse: %q isn't an RFC 3339 timestamp, like 2025-01-31T09:30:00Z", s)
		}
		return float64(t.UnixNano()) / 1e9, nil
	})

	// math and uuid
	def("math.abs", []string{"x"}, func(_ *frame, a map[string]any) (any, error) {
		v, err := need(a, "math.abs", "x")
		if err != nil {
			return nil, err
		}
		switch n := v.(type) {
		case int64:
			if n < 0 {
				return -n, nil
			}
			return n, nil
		case float64:
			return math.Abs(n), nil
		}
		return nil, newErr("TypeError", "math.abs needs a number, got a %s", typeName(v))
	})
	def("math.floor", []string{"x"}, func(_ *frame, a map[string]any) (any, error) {
		x, err := numArg(a, "math.floor", "x")
		return int64(math.Floor(x)), err
	})
	pick := func(name string, less func(a, b float64) bool) {
		def(name, []string{"x", "y"}, func(_ *frame, a map[string]any) (any, error) {
			x, err := need(a, name, "x")
			if err != nil {
				return nil, err
			}
			y, err := need(a, name, "y")
			if err != nil {
				return nil, err
			}
			if !isNumber(x) || !isNumber(y) {
				return nil, newErr("TypeError", "%s needs two numbers, got a %s and a %s", name, typeName(x), typeName(y))
			}
			if less(toFloat(x), toFloat(y)) {
				return x, nil
			}
			return y, nil
		})
	}
	pick("math.max", func(a, b float64) bool { return a > b })
	pick("math.min", func(a, b float64) bool { return a < b })
	def("uuid.generate", nil, func(f *frame, _ map[string]any) (any, error) {
		if f.m.env.UUID != nil {
			return f.m.env.UUID(), nil
		}
		return uuid.NewString(), nil
	})
}

func mergeNested(x, y map[string]any) map[string]any {
	out := copyVal(x).(map[string]any)
	for k, v := range y {
		if vm, ok := v.(map[string]any); ok {
			if om, ok := out[k].(map[string]any); ok {
				out[k] = mergeNested(om, vm)
				continue
			}
		}
		out[k] = copyVal(v)
	}
	return out
}

// retryable is the default retry predicates: the HTTP codes, and failures
// to connect or answer in time.
func retryable(e any, codes ...int) bool {
	we := &wfError{val: e}
	if we.hasTag("ConnectionError") || we.hasTag("TimeoutError") {
		return true
	}
	for _, c := range codes {
		if we.code() == c {
			return true
		}
	}
	return false
}

// ---- http ----

const maxHTTPBody = 2 << 20 // as Workflows caps a response

func httpRequest(f *frame, method string, a map[string]any) (any, error) {
	fn := "http." + strings.ToLower(method)
	raw, err := strArg(a, fn, "url")
	if err != nil {
		return nil, err
	}
	u, perr := url.Parse(raw)
	if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, newErr("ValueError", "%s: %q isn't an http or https URL", fn, raw)
	}
	if q, ok := a["query"]; ok && q != nil {
		qm, ok := q.(map[string]any)
		if !ok {
			return nil, newErr("TypeError", "%s: query must be a map, got a %s", fn, typeName(q))
		}
		vals := u.Query()
		for k, v := range qm {
			if l, ok := v.([]any); ok {
				for _, e := range l {
					vals.Add(k, toText(e))
				}
				continue
			}
			vals.Set(k, toText(v))
		}
		u.RawQuery = vals.Encode()
	}
	var body io.Reader
	contentType := ""
	switch b := a["body"].(type) {
	case nil:
	case string:
		body = strings.NewReader(b)
	case []byte:
		body = strings.NewReader(string(b))
	default:
		enc, err := encodeJSON(b)
		if err != nil {
			return nil, newErr("ValueError", "%s: the body can't be written as JSON: %s", fn, err)
		}
		body, contentType = strings.NewReader(string(enc)), "application/json"
	}
	timeout := 300 * time.Second
	if t, ok := a["timeout"]; ok && t != nil {
		if !isNumber(t) {
			return nil, newErr("TypeError", "%s: timeout must be a number of seconds", fn)
		}
		timeout = time.Duration(toFloat(t) * float64(time.Second))
	}
	ctx, cancel := context.WithTimeout(f.ctx, timeout)
	defer cancel()
	req, rerr := http.NewRequestWithContext(ctx, method, u.String(), body)
	if rerr != nil {
		return nil, newErr("ValueError", "%s: %s", fn, rerr)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("User-Agent", "Google-Cloud-Workflows")
	if h, ok := a["headers"].(map[string]any); ok {
		for k, v := range h {
			req.Header.Set(k, toText(v))
		}
	}
	res, err := f.m.env.HTTP.Do(req)
	if err != nil {
		if f.ctx.Err() != nil {
			return nil, f.ctx.Err()
		}
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			return nil, &wfError{val: map[string]any{"message": "TimeoutError: the request to " + u.Host + " timed out", "tags": []any{"TimeoutError"}}}
		}
		return nil, &wfError{val: map[string]any{"message": "ConnectionError: couldn't connect to " + u.Host + ": " + err.Error(), "tags": []any{"ConnectionError"}}}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxHTTPBody))
	if err != nil {
		if f.ctx.Err() != nil {
			return nil, f.ctx.Err()
		}
		return nil, &wfError{val: map[string]any{"message": "ConnectionError: reading the response from " + u.Host + " failed: " + err.Error(), "tags": []any{"ConnectionError"}}}
	}
	headers := map[string]any{}
	for k, v := range res.Header {
		headers[strings.ToLower(k)] = strings.Join(v, ",")
	}
	var parsed any = string(data)
	if strings.Contains(res.Header.Get("Content-Type"), "json") {
		if v, err := decodeJSON(data); err == nil {
			parsed = v
		}
	}
	out := map[string]any{"code": int64(res.StatusCode), "headers": headers, "body": parsed}
	if res.StatusCode >= 400 {
		return nil, &wfError{val: map[string]any{
			"message": "HTTP server responded with error code " + strconv.Itoa(res.StatusCode),
			"tags":    []any{"HttpError"}, "code": out["code"], "headers": headers, "body": parsed}}
	}
	return out, nil
}
