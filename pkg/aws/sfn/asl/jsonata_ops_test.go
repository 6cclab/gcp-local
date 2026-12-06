package asl

import (
	"reflect"
	"testing"
)

func TestJSONata2Operators(t *testing.T) {
	q := Query{
		Input: Object{
			"zero": 0.0, "empty": "", "no": false, "list": []any{}, "none": nil, "name": "Ada", "n": 4.0,
			"text": "a ?? b", "items": []any{Object{"v": 1.0}, Object{"v": 0.0}},
			"user": Object{"nick": ""},
		},
	}
	for _, tc := range []struct {
		expression string
		want       any
	}{
		// Elvis: a falsy left gives the right.
		{`{% $states.input.name ?: "x" %}`, "Ada"},
		{`{% $states.input.zero ?: "x" %}`, "x"},
		{`{% $states.input.empty ?: "x" %}`, "x"},
		{`{% $states.input.no ?: "x" %}`, "x"},
		{`{% $states.input.list ?: "x" %}`, "x"},
		{`{% $states.input.none ?: "x" %}`, "x"},
		{`{% $states.input.missing ?: "x" %}`, "x"},
		{`{% $states.input.n ?: 0 %}`, 4.0},
		// Coalescing: only an undefined left gives the right.
		{`{% $states.input.missing ?? "x" %}`, "x"},
		// JSONata 2.0 binds ?: and ?? at 40, tighter than and (30) and or
		// (25) and as tight as = (left-associative): a and (b ?: c), but
		// (a = b) ?? c.
		{`{% false or $states.input.zero ?: "x" %}`, true},
		{`{% true and $states.input.zero ?: "x" %}`, true},
		{`{% $states.input.zero = 1 ?? "x" %}`, false},
		{`{% $states.input.zero ?? "x" %}`, 0.0},
		{`{% $states.input.empty ?? "x" %}`, ""},
		{`{% $states.input.no ?? "x" %}`, false},
		{`{% [] ?? "x" %}`, []any{}},
		{`{% $states.input.none ?? "x" %}`, nil},
		{`{% $states.input.name ?? "x" %}`, "Ada"},
		// Chains are right-associative.
		{`{% $states.input.missing ?? $states.input.gone ?? "last" %}`, "last"},
		{`{% $states.input.missing ?? $states.input.name ?? "last" %}`, "Ada"},
		{`{% $states.input.zero ?: $states.input.empty ?: "last" %}`, "last"},
		{`{% $states.input.zero ?: $states.input.name ?: "last" %}`, "Ada"},
		{`{% $states.input.missing ?? $states.input.zero ?: "mixed" %}`, "mixed"},
		// Nesting, in groups, calls and the right operand.
		{`{% ($states.input.missing ?? "a") & "-" & ($states.input.zero ?: "b") %}`, "a-b"},
		{`{% $uppercase($states.input.missing ?? "inner") %}`, "INNER"},
		{`{% $states.input.missing ?? ($states.input.gone ?? "deep") %}`, "deep"},
		{`{% $states.input.missing ?? ($states.input.zero ?: "deep") %}`, "deep"},
		{`{% [$states.input.zero ?: 1, $states.input.missing ?? 2] %}`, []any{1.0, 2.0}},
		{`{% {"a": $states.input.missing ?? 1, "b": $states.input.zero ?: 2} %}`, Object{"a": 1.0, "b": 2.0}},
		{`{% $states.input.items.(v ?: -1) %}`, []any{1.0, -1.0}},
		{`{% $map($states.input.items, function($i) { $i.v ?: "none" }) %}`, []any{1.0, "none"}},
		{`{% $states.input.user.nick ?: $states.input.name %}`, "Ada"},
		// Precedence: both bind looser than the operators around them.
		{`{% $states.input.n + 1 ?: 9 %}`, 5.0},
		{`{% $states.input.zero + 0 ?: 9 %}`, 9.0},
		{`{% $states.input.missing & "x" ?? "y" %}`, "x"},
		{`{% $states.input.zero = 0 and $states.input.n > 1 ?: "f" %}`, true},
		{`{% $states.input.n > 1 ? $states.input.missing ?? "inner" : "no" %}`, "inner"},
		{`{% $states.input.n > 9 ? "no" : $states.input.missing ?? "else" %}`, "else"},
		{`{% $states.input.missing ?? $states.input.n > 1 ? "yes" : "no" %}`, "yes"},
		{`{% ($x := $states.input.missing ?? 7; $x + 1) %}`, 8.0},
		// Operators inside strings, names and comments are text.
		{`{% $states.input.text ?? "??" %}`, "a ?? b"},
		{`{% "a ?: b" & ($states.input.missing ?? "?:") %}`, "a ?: b?:"},
		{`{% 'it ?? is' ?? "x" %}`, "it ?? is"},
		{"{% $states.input.`text` ?? \"x\" %}", "a ?? b"},
		{`{% $states.input.missing ?? "q\"?? " %}`, `q"?? `},
		{`{% $replace("a1", /\d ?:/, "") ?? "x" %}`, "a1"},
		// An operand written with a ternary still groups as in JSONata.
		{`{% $states.input.n ? "t" : "f" %}`, "t"},
	} {
		got, err := q.Eval(tc.expression)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s = %#v, %v; want %#v", tc.expression, got, err, tc.want)
		}
	}
}

func TestJSONata2OperatorsEvaluateTheLeftOperandOnce(t *testing.T) {
	for expression, want := range map[string]struct {
		value any
		calls int
	}{
		`{% $random() ?: 0 %}`:               {1.0, 1},
		`{% $random() ?? 0 %}`:               {1.0, 1},
		`{% $random() ?? $random() %}`:       {1.0, 1},
		`{% $random() ?: $random() %}`:       {1.0, 1},
		`{% ($random() ?? 0) + 10 %}`:        {11.0, 1},
		`{% $nothing ?? $random() %}`:        {1.0, 1},
		`{% $nothing ?: ($random() ?? 5) %}`: {1.0, 1},
	} {
		calls := 0
		q := Query{Random: func() float64 { calls++; return float64(calls) }}
		got, err := q.Eval(expression)
		if err != nil || got != want.value || calls != want.calls {
			t.Errorf("%s = %v after %d calls, %v; want %v after %d", expression, got, calls, err, want.value, want.calls)
		}
	}
}

func TestRewriteOperators(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`a`, `a`},
		{`a ?: b`, `($_op1 := a; $_op1 ? $_op1 : (b))`},
		{`a ?? b`, `($_op1 := a; $exists($_op1) ? $_op1 : (b))`},
		{`a ?? b ?? c`, `($_op2 := a; $exists($_op2) ? $_op2 : (($_op1 := b; $exists($_op1) ? $_op1 : (c))))`},
		{`"?? ?:"`, `"?? ?:"`},
		{`x ? ?: y`, `x ? ?: y`}, // operand missing: left for the parser to reject
		{`?? y`, `?? y`},
		{`f(a ?? b, c)`, `f(($_op1 := a; $exists($_op1) ? $_op1 : (b)), c)`},
		{`c ? a ?: b : d`, `c ? ($_op1 := a; $_op1 ? $_op1 : (b)) : d`},
		{`1 / 2 ?: 3`, `($_op1 := 1 / 2; $_op1 ? $_op1 : (3))`},
	} {
		if got := rewriteOperators(tc.in); got != tc.want {
			t.Errorf("rewriteOperators(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}
}

func TestJSONata2OperatorsMissingAnOperandAreErrors(t *testing.T) {
	for _, expression := range []string{`{% ?? 1 %}`, `{% 1 ?? %}`, `{% 1 ?: %}`, `{% ?: %}`} {
		if err := ValidateExpression(expression); err == nil {
			t.Errorf("%s should not compile", expression)
		}
	}
	if err := ValidateExpression(`{% $a ?? $b ?: 3 %}`); err != nil {
		t.Errorf("valid expression rejected: %v", err)
	}
}
