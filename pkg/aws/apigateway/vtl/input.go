package vtl

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Request is what $input reads: the body and the request's parameters.
type Request struct {
	Body   string
	Path   map[string]string
	Query  map[string]string
	Header map[string]string
}

// Env builds the variables a mapping template sees: $input, $util,
// $context and $stageVariables.
func Env(req Request, context map[string]any, stage map[string]string) map[string]any {
	stageVars := map[string]any{}
	for k, v := range stage {
		stageVars[k] = v
	}
	if context == nil {
		context = map[string]any{}
	}
	return map[string]any{"input": &input{req: req}, "util": util{}, "context": context, "stageVariables": stageVars}
}

type input struct{ req Request }

func (in *input) Get(name string) (any, bool) {
	if name == "body" {
		return in.req.Body, true
	}
	return nil, false
}

func (in *input) Call(name string, args []any) (any, error) {
	switch name {
	case "body":
		return in.req.Body, nil
	case "json", "path":
		if len(args) != 1 {
			return nil, fmt.Errorf("$input.%s() takes one JSONPath argument", name)
		}
		path := Format(args[0])
		if name == "json" && strings.TrimSpace(path) == "$" && json.Valid([]byte(in.req.Body)) {
			return strings.TrimSpace(in.req.Body), nil
		}
		root, err := in.parsedBody()
		if err != nil {
			return nil, err
		}
		v, found, err := JSONPath(root, path)
		if err != nil {
			return nil, err
		}
		if name == "path" {
			return v, nil
		}
		if !found {
			return "", nil
		}
		return marshal(v)
	case "params":
		if len(args) == 0 {
			return map[string]any{"path": strMap(in.req.Path), "querystring": strMap(in.req.Query), "header": strMap(in.req.Header)}, nil
		}
		key := Format(args[0])
		for _, m := range []map[string]string{in.req.Path, in.req.Query} {
			if v, ok := m[key]; ok {
				return v, nil
			}
		}
		for k, v := range in.req.Header {
			if strings.EqualFold(k, key) {
				return v, nil
			}
		}
		return "", nil
	}
	return nil, &UnsupportedError{"The method $input." + name + "()"}
}

func (in *input) parsedBody() (any, error) {
	var v any
	dec := json.NewDecoder(strings.NewReader(in.req.Body))
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("the request body isn't JSON, so $input can't read it with a JSONPath: %v", err)
	}
	return v, nil
}

func strMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func marshal(v any) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// JSONPath reads the part of v a path names. It supports $, .name,
// ['name'], [n] and [*]; found is false when the path leads nowhere.
func JSONPath(v any, path string) (out any, found bool, err error) {
	path = strings.TrimSpace(path)
	if !strings.HasPrefix(path, "$") {
		return nil, false, fmt.Errorf("the JSONPath %q must start with $", path)
	}
	cur := []any{v}
	multi := false
	rest := path[1:]
	for rest != "" {
		var key string
		wild := false
		switch {
		case strings.HasPrefix(rest, ".."):
			return nil, false, &UnsupportedError{"The JSONPath recursive descent in " + path}
		case strings.HasPrefix(rest, ".*"):
			wild, rest = true, rest[2:]
		case rest[0] == '.':
			end := strings.IndexAny(rest[1:], ".[")
			if end < 0 {
				end = len(rest) - 1
			}
			key, rest = rest[1:1+end], rest[1+end:]
			if key == "" || strings.ContainsAny(key, "()?@") {
				return nil, false, &UnsupportedError{"The JSONPath step " + strconv.Quote(key) + " in " + path}
			}
		case rest[0] == '[':
			end := strings.Index(rest, "]")
			if end < 0 {
				return nil, false, fmt.Errorf("the JSONPath %q has a [ that never closes", path)
			}
			inner := rest[1:end]
			rest = rest[end+1:]
			switch {
			case inner == "*":
				wild = true
			case len(inner) >= 2 && (inner[0] == '\'' || inner[0] == '"') && inner[len(inner)-1] == inner[0]:
				key = inner[1 : len(inner)-1]
			default:
				if _, err := strconv.Atoi(inner); err != nil {
					return nil, false, &UnsupportedError{"The JSONPath step [" + inner + "] in " + path}
				}
				key = inner
			}
		default:
			return nil, false, fmt.Errorf("the JSONPath %q has an unexpected %q", path, rest[:1])
		}
		var next []any
		for _, c := range cur {
			switch c := c.(type) {
			case map[string]any:
				if wild {
					for _, k := range sortedKeys(c) {
						next = append(next, c[k])
					}
				} else if x, ok := c[key]; ok {
					next = append(next, x)
				}
			case []any:
				if wild {
					next = append(next, c...)
				} else if i, err := strconv.Atoi(key); err == nil && i >= 0 && i < len(c) {
					next = append(next, c[i])
				}
			}
		}
		if wild {
			multi = true
		}
		cur = next
	}
	if multi {
		if cur == nil {
			cur = []any{}
		}
		return cur, true, nil
	}
	if len(cur) == 0 {
		return nil, false, nil
	}
	return cur[0], true, nil
}

type util struct{}

func (util) Get(string) (any, bool) { return nil, false }

func (util) Call(name string, args []any) (any, error) {
	if len(args) != 1 {
		if name == "escapeJavaScript" || name == "parseJson" || name == "urlEncode" || name == "urlDecode" || name == "base64Encode" || name == "base64Decode" {
			return nil, fmt.Errorf("$util.%s() takes one argument", name)
		}
		return nil, &UnsupportedError{"The method $util." + name + "()"}
	}
	s := Format(args[0])
	switch name {
	case "escapeJavaScript":
		return escapeJavaScript(s), nil
	case "parseJson":
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			return nil, fmt.Errorf("$util.parseJson() got text that isn't JSON: %v", err)
		}
		return v, nil
	case "urlEncode":
		return url.QueryEscape(s), nil
	case "urlDecode":
		out, err := url.QueryUnescape(s)
		if err != nil {
			return nil, fmt.Errorf("$util.urlDecode() got text that isn't URL-encoded: %v", err)
		}
		return out, nil
	case "base64Encode":
		return base64.StdEncoding.EncodeToString([]byte(s)), nil
	case "base64Decode":
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			b, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
		}
		if err != nil {
			return nil, fmt.Errorf("$util.base64Decode() got text that isn't base64: %v", err)
		}
		return string(b), nil
	}
	return nil, &UnsupportedError{"The method $util." + name + "()"}
}

// escapeJavaScript escapes as Apache Commons Lang's escapeJavaScript does,
// which API Gateway's $util.escapeJavaScript uses: quotes (both kinds), the
// backslash and slash, control characters, and anything outside ASCII.
func escapeJavaScript(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\f':
			b.WriteString(`\f`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '"':
			b.WriteString(`\"`)
		case r == '\'':
			b.WriteString(`\'`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '/':
			b.WriteString(`\/`)
		case r < 32 || r > 0x7f:
			if r > 0xffff && utf8.ValidRune(r) {
				r1, r2 := utf16Pair(r)
				fmt.Fprintf(&b, `\u%04X\u%04X`, r1, r2)
			} else {
				fmt.Fprintf(&b, `\u%04X`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func utf16Pair(r rune) (rune, rune) {
	r -= 0x10000
	return 0xd800 + (r>>10)&0x3ff, 0xdc00 + r&0x3ff
}
