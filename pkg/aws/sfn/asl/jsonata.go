package asl

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math"
	"math/rand/v2"
	"strings"
	"time"

	jsonata "github.com/blues/jsonata-go"
	"github.com/blues/jsonata-go/jlib"
	"github.com/blues/jsonata-go/jtypes"
)

const (
	JSONPath = "JSONPath"
	JSONata  = "JSONata"
)

// queryError is a failed JSONata expression. It reaches Retry and Catch as
// States.QueryEvaluationError.
type queryError struct{ message string }

func (e *queryError) Error() string { return e.message }

func queryErrorf(format string, args ...any) error {
	return &queryError{fmt.Sprintf(format, args...)}
}

// IsExpression reports whether a string is a JSONata expression: it starts
// with "{%" and ends with "%}", with nothing before or after.
func IsExpression(text string) bool {
	return len(text) >= 4 && strings.HasPrefix(text, "{%") && strings.HasSuffix(text, "%}")
}

func expressionBody(text string) string { return text[2 : len(text)-2] }

// Query is the scope a JSONata expression sees: $states, the workflow
// variables, and the AWS functions that need the clock or randomness.
type Query struct {
	Input       any
	Result      any
	HasResult   bool
	ErrorOutput any
	HasError    bool
	Context     Object
	Vars        Object
	Now         time.Time
	Random      func() float64
	UUID        func() string
}

func (q Query) states() Object {
	states := Object{"input": q.Input, "context": q.Context}
	if q.HasResult {
		states["result"] = q.Result
	}
	if q.HasError {
		states["errorOutput"] = q.ErrorOutput
	}
	return states
}

// Eval evaluates the text between the {% and %} markers. An expression that
// returns nothing is an error, because JSON cannot hold an undefined value.
func (q Query) Eval(text string) (any, error) {
	if !IsExpression(text) {
		return nil, queryErrorf("%q is not a JSONata expression", text)
	}
	source := expressionBody(text)
	expression, err := jsonata.Compile(rewriteOperators(source))
	if err != nil {
		return nil, queryErrorf("The JSONata expression '%s' is not valid: %v", strings.TrimSpace(source), err)
	}
	// The library reads a Go nil as undefined; JSON null is a nil pointer.
	vars := Object{}
	for name, value := range q.Vars {
		vars[name] = nullable(value)
	}
	vars["states"] = nullable(q.states())
	if err := expression.RegisterVars(vars); err != nil {
		return nil, queryErrorf("%v", err)
	}
	if err := expression.RegisterExts(q.extensions()); err != nil {
		return nil, queryErrorf("%v", err)
	}
	value, err := expression.Eval(nullable(q.Input))
	if errors.Is(err, jsonata.ErrUndefined) {
		return nil, queryErrorf("The JSONata expression '%s' returned nothing (undefined).", strings.TrimSpace(source))
	}
	if err != nil {
		return nil, queryErrorf("The JSONata expression '%s' failed: %v", strings.TrimSpace(source), err)
	}
	// Normalise to the shapes the rest of the interpreter uses.
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, queryErrorf("The JSONata expression '%s' returned a value that is not JSON: %v", strings.TrimSpace(source), err)
	}
	var normal any
	if err := json.Unmarshal(raw, &normal); err != nil {
		return nil, queryErrorf("%v", err)
	}
	return normal, nil
}

// Template evaluates every JSONata string in a JSON value, however deeply
// nested. Other values are returned unchanged.
func (q Query) Template(template any) (any, error) {
	switch value := template.(type) {
	case string:
		if IsExpression(value) {
			return q.Eval(value)
		}
		return value, nil
	case Object:
		out := make(Object, len(value))
		for key, child := range value {
			resolved, err := q.Template(child)
			if err != nil {
				return nil, err
			}
			out[key] = resolved
		}
		return out, nil
	case []any:
		out := make([]any, len(value))
		for i, child := range value {
			resolved, err := q.Template(child)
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

// Number resolves a numeric field that is a literal or an expression.
func (q Query) Number(value any) (float64, error) {
	if text, ok := value.(string); ok {
		resolved, err := q.Eval(text)
		if err != nil {
			return 0, err
		}
		value = resolved
	}
	number, ok := value.(float64)
	if !ok {
		return 0, queryErrorf("Expected a number but the value is %s", jsonString(value))
	}
	return number, nil
}

func nullable(value any) any {
	switch v := value.(type) {
	case nil:
		return (*any)(nil)
	case Object:
		out := make(Object, len(v))
		for key, child := range v {
			out[key] = nullable(child)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, child := range v {
			out[i] = nullable(child)
		}
		return out
	default:
		return value
	}
}

func jsonString(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func (q Query) extensions() map[string]jsonata.Extension {
	random := q.Random
	if random == nil {
		random = rand.Float64
	}
	id := q.UUID
	if id == nil {
		id = func() string { return "00000000-0000-4000-8000-000000000000" }
	}
	millis := q.Now.UnixMilli()
	return map[string]jsonata.Extension{
		// The clock is the service's, so a stepped test clock moves $now().
		"now": {Func: func(picture, zone jtypes.OptionalString) (string, error) {
			return jlib.FromMillis(millis, picture, zone)
		}},
		"millis": {Func: func() int64 { return millis }},
		"uuid":   {Func: func() string { return id() }},
		"random": {Func: func(seed jtypes.OptionalFloat64) float64 {
			if seed.IsSet() {
				return rand.New(rand.NewPCG(uint64(int64(seed.Float64)), 0)).Float64()
			}
			return random()
		}},
		"partition": {Func: func(items []any, size float64) ([]any, error) {
			chunk := int(math.Floor(size))
			if chunk < 1 {
				return nil, fmt.Errorf("$partition needs a chunk size of at least 1")
			}
			out := []any{}
			for start := 0; start < len(items); start += chunk {
				out = append(out, items[start:min(start+chunk, len(items))])
			}
			return out, nil
		}},
		"range": {Func: func(first, last, step float64) ([]any, error) {
			from, to, delta := int(math.Floor(first)), int(math.Floor(last)), int(math.Floor(step))
			if delta == 0 || (to > from && delta < 0) || (to < from && delta > 0) {
				return nil, fmt.Errorf("$range needs a step that moves from %d toward %d", from, to)
			}
			out := []any{}
			for value := from; (delta > 0 && value <= to) || (delta < 0 && value >= to); value += delta {
				out = append(out, float64(value))
				if len(out) > 1000 {
					return nil, fmt.Errorf("$range can produce at most 1000 values")
				}
			}
			return out, nil
		}},
		"hash": {Func: func(data, algorithm string) (string, error) {
			var h hash.Hash
			switch algorithm {
			case "MD5":
				h = md5.New()
			case "SHA-1":
				h = sha1.New()
			case "SHA-256":
				h = sha256.New()
			case "SHA-384":
				h = sha512.New384()
			case "SHA-512":
				h = sha512.New()
			default:
				return "", fmt.Errorf("$hash does not support the algorithm %q", algorithm)
			}
			h.Write([]byte(data))
			return hex.EncodeToString(h.Sum(nil)), nil
		}},
		"parse": {Func: func(text string) (any, error) {
			var value any
			if err := json.Unmarshal([]byte(text), &value); err != nil {
				return nil, fmt.Errorf("$parse: %v", err)
			}
			return value, nil
		}},
	}
}

// ValidateExpression compiles an expression without running it.
func ValidateExpression(text string) error {
	if !IsExpression(text) {
		return fmt.Errorf("a JSONata expression must start with {%% and end with %%}")
	}
	if _, err := jsonata.Compile(rewriteOperators(expressionBody(text))); err != nil {
		return err
	}
	return nil
}
