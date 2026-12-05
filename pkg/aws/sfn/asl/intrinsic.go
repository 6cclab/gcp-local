package asl

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// Template evaluates the dynamic members of a payload template recursively.
func (e Env) Template(template any) (any, error) {
	switch value := template.(type) {
	case Object:
		out := make(Object, len(value))
		for _, key := range slices.Sorted(maps.Keys(value)) {
			child := value[key]
			var err error
			if name, dynamic := strings.CutSuffix(key, ".$"); dynamic {
				expression, ok := child.(string)
				if !ok {
					return nil, fmt.Errorf("%s must contain a path or intrinsic", key)
				}
				key = name
				child, err = e.Eval(expression)
			} else {
				child, err = e.Template(child)
			}
			if err != nil {
				return nil, err
			}
			if _, exists := out[key]; exists {
				return nil, fmt.Errorf("duplicate payload key %q", key)
			}
			out[key] = child
		}
		return out, nil
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			resolved, err := e.Template(item)
			if err != nil {
				return nil, err
			}
			out[i] = resolved
		}
		return out, nil
	default:
		return value, nil
	}
}

func (e Env) Eval(expression string) (any, error) {
	parser := expressionParser{env: e, rest: expression}
	value, err := parser.value(0)
	if err == nil && strings.TrimSpace(parser.rest) != "" {
		err = fmt.Errorf("unexpected text in %q", expression)
	}
	return value, err
}

type expressionParser struct {
	env  Env
	rest string
}

func (p *expressionParser) value(depth int) (any, error) {
	p.rest = strings.TrimSpace(p.rest)
	invalid := fmt.Errorf("invalid intrinsic expression near %q", p.rest)
	if len(p.rest) == 0 || depth > 10 {
		return nil, invalid
	}
	if p.rest[0] == '\'' {
		var out strings.Builder
		for i := 1; i < len(p.rest); i++ {
			switch p.rest[i] {
			case '\'':
				p.rest = p.rest[i+1:]
				return out.String(), nil
			case '\\':
				i++
				if i == len(p.rest) {
					return nil, invalid
				}
				if strings.ContainsRune("{}", rune(p.rest[i])) {
					out.WriteByte('\\')
				}
			}
			out.WriteByte(p.rest[i])
		}
		return nil, invalid
	}
	if strings.HasPrefix(p.rest, "States.") {
		name, rest, ok := strings.Cut(p.rest, "(")
		if !ok {
			return nil, invalid
		}
		p.rest = strings.TrimSpace(rest)
		args := []any{}
		if !strings.HasPrefix(p.rest, ")") {
			for {
				arg, err := p.value(depth + 1)
				if err != nil {
					return nil, err
				}
				args = append(args, arg)
				p.rest = strings.TrimSpace(p.rest)
				if !strings.HasPrefix(p.rest, ",") {
					break
				}
				p.rest = p.rest[1:]
			}
		}
		if !strings.HasPrefix(p.rest, ")") {
			return nil, invalid
		}
		p.rest = p.rest[1:]
		return p.env.intrinsic(name, args)
	}
	var quote byte
	brackets := 0
	i := 0
	for ; i < len(p.rest); i++ {
		c := p.rest[i]
		if quote != 0 {
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if brackets == 0 && (c == ',' || c == ')' || c == ' ' || c == '\t' || c == '\n') {
			break
		}
		switch c {
		case '[', '{':
			brackets++
		case ']', '}':
			brackets--
		case '\'', '"':
			quote = c
		}
	}
	token := p.rest[:min(i, len(p.rest))]
	p.rest = p.rest[min(i, len(p.rest)):]
	if strings.HasPrefix(token, "$") {
		if value, ok := p.env.Lookup(token); ok {
			return value, nil
		}
		return nil, fmt.Errorf("JSONPath %q could not be found", token)
	}
	var value any
	if json.Unmarshal([]byte(token), &value) != nil {
		return nil, invalid
	}
	return value, nil
}

func (e Env) intrinsic(name string, args []any) (result any, err error) {
	invalid := fmt.Errorf("invalid arguments for %s", name)
	defer func() {
		if recover() != nil {
			result, err = nil, invalid
		}
	}()
	arity := map[string]int{
		"StringToJson": 1, "JsonToString": 1, "ArrayPartition": 2, "ArrayContains": 2, "ArrayRange": 3,
		"ArrayGetItem": 2, "ArrayLength": 1, "ArrayUnique": 1, "Base64Encode": 1, "Base64Decode": 1,
		"Hash": 2, "JsonMerge": 3, "MathAdd": 2, "StringSplit": 2, "UUID": 0,
	}
	function := strings.TrimPrefix(name, "States.")
	if count, ok := arity[function]; ok && len(args) != count {
		return nil, invalid
	}
	str := func(i int) string { return args[i].(string) }
	array := func(i int) []any { return args[i].([]any) }
	integer := func(i int) int64 {
		value := math.Round(args[i].(float64))
		if value < math.MinInt32 || value > math.MaxInt32 {
			panic(invalid)
		}
		return int64(value)
	}
	switch function {
	case "Format":
		var out strings.Builder
		format := str(0)
		index := 1
		for i := 0; i < len(format); i++ {
			switch {
			case format[i] == '\\' && i+1 < len(format):
				i++
				out.WriteByte(format[i])
			case strings.HasPrefix(format[i:], "{}"):
				if s, ok := args[index].(string); ok {
					out.WriteString(s)
				} else {
					raw, _ := json.Marshal(args[index])
					out.Write(raw)
				}
				index++
				i++
			case format[i] == '{' || format[i] == '}':
				return nil, invalid
			default:
				out.WriteByte(format[i])
			}
		}
		if index != len(args) {
			return nil, invalid
		}
		return out.String(), nil
	case "StringToJson":
		var value any
		err := json.Unmarshal([]byte(str(0)), &value)
		return value, err
	case "JsonToString":
		value, err := json.Marshal(args[0])
		return string(value), err
	case "Array":
		return args, nil
	case "ArrayPartition":
		values, size := array(0), int(integer(1))
		if size < 1 {
			return nil, invalid
		}
		out := []any{}
		for chunk := range slices.Chunk(values, size) {
			out = append(out, chunk)
		}
		return out, nil
	case "ArrayContains":
		return slices.ContainsFunc(array(0), func(value any) bool { return reflect.DeepEqual(value, args[1]) }), nil
	case "ArrayRange":
		start, end, step := integer(0), integer(1), integer(2)
		if step == 0 {
			return nil, invalid
		}
		out := []any{}
		for value := start; (step > 0 && value <= end) || (step < 0 && value >= end); value += step {
			if len(out) == 1000 {
				return nil, invalid
			}
			out = append(out, float64(value))
		}
		return out, nil
	case "ArrayGetItem":
		return array(0)[integer(1)], nil
	case "ArrayLength":
		return float64(len(array(0))), nil
	case "ArrayUnique":
		seen := map[string]bool{}
		out := []any{}
		for _, value := range array(0) {
			raw, _ := json.Marshal(value)
			if !seen[string(raw)] {
				out = append(out, value)
				seen[string(raw)] = true
			}
		}
		return out, nil
	case "Base64Encode":
		return base64.StdEncoding.EncodeToString([]byte(str(0))), nil
	case "Base64Decode":
		raw, err := base64.StdEncoding.DecodeString(str(0))
		return string(raw), err
	case "Hash":
		value := []byte(str(0))
		switch str(1) {
		case "MD5":
			return fmt.Sprintf("%x", md5.Sum(value)), nil
		case "SHA-1":
			return fmt.Sprintf("%x", sha1.Sum(value)), nil
		case "SHA-256":
			return fmt.Sprintf("%x", sha256.Sum256(value)), nil
		case "SHA-384":
			return fmt.Sprintf("%x", sha512.Sum384(value)), nil
		case "SHA-512":
			return fmt.Sprintf("%x", sha512.Sum512(value)), nil
		default:
			return nil, invalid
		}
	case "JsonMerge":
		if args[2] != false {
			return nil, invalid
		}
		out := maps.Clone(args[0].(Object))
		maps.Copy(out, args[1].(Object))
		return out, nil
	case "MathAdd":
		sum := integer(0) + integer(1)
		if sum < math.MinInt32 || sum > math.MaxInt32 {
			return nil, invalid
		}
		return float64(sum), nil
	case "MathRandom":
		if len(args) < 2 || len(args) > 3 {
			return nil, invalid
		}
		start, end := integer(0), integer(1)
		if end <= start {
			return nil, invalid
		}
		random := e.Random
		if random == nil {
			random = rand.Float64
		}
		if len(args) == 3 {
			seed := uint64(integer(2))
			random = rand.New(rand.NewPCG(seed, seed)).Float64
		}
		return float64(start) + math.Floor(random()*float64(end-start)), nil
	case "StringSplit":
		fields := strings.FieldsFunc(str(0), func(r rune) bool { return strings.ContainsRune(str(1), r) })
		out := make([]any, len(fields))
		for i, field := range fields {
			out[i] = field
		}
		return out, nil
	case "UUID":
		if e.UUID != nil {
			return e.UUID(), nil
		}
		return uuid.NewString(), nil
	default:
		return nil, fmt.Errorf("unknown intrinsic %s", strconv.Quote(name))
	}
}
