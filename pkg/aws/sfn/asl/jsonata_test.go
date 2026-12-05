package asl

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func testQuery() Query {
	return Query{
		Input:   Object{"name": "Ada", "items": []any{1.0, 2.0, 3.0}, "nothing": nil},
		Context: Object{"Execution": Object{"Name": "run"}},
		Vars:    Object{"limit": 2.0, "flag": nil},
		Now:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Random:  func() float64 { return .25 },
		UUID:    func() string { return "fixed-id" },
	}
}

func TestJSONataEvaluation(t *testing.T) {
	q := testQuery()
	q.Result, q.HasResult = Object{"count": 4.0}, true
	for _, tc := range []struct {
		expression string
		want       any
	}{
		{`{% $states.input.name %}`, "Ada"},
		{`{% $states.input.name & "!" %}`, "Ada!"},
		{`{% $sum($states.input.items) %}`, 6.0},
		{`{% $states.input.items[$ > $limit] %}`, 3.0},
		{`{% $states.result.count * 2 %}`, 8.0},
		{`{% $states.context.Execution.Name %}`, "run"},
		{`{% $states.input.nothing %}`, nil},
		{`{% $limit > 1 ? "many" : "few" %}`, "many"},
		{`{% {"total": $count($states.input.items)} %}`, Object{"total": 3.0}},
		{`{% $now() %}`, "2026-01-02T03:04:05.000Z"},
		{`{% $millis() %}`, float64(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).UnixMilli())},
		{`{% $uuid() %}`, "fixed-id"},
		{`{% $random() %}`, .25},
		{`{% $partition([1,2,3,4,5], 2) %}`, []any{[]any{1.0, 2.0}, []any{3.0, 4.0}, []any{5.0}}},
		{`{% $range(0, 10, 5) %}`, []any{0.0, 5.0, 10.0}},
		{`{% $range(3, 1, -1) %}`, []any{3.0, 2.0, 1.0}},
		{`{% $hash("a", "MD5") %}`, "0cc175b9c0f1b6a831c399e269772661"},
		{`{% $hash("a", "SHA-256") %}`, "ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb"},
		{`{% $parse('{"a":[1]}') %}`, Object{"a": []any{1.0}}},
	} {
		got, err := q.Eval(tc.expression)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s = %#v, %v; want %#v", tc.expression, got, err, tc.want)
		}
	}
}

func TestJSONataSeededRandomRepeats(t *testing.T) {
	q := testQuery()
	first, err := q.Eval(`{% $random(7) %}`)
	second, _ := q.Eval(`{% $random(7) %}`)
	if err != nil || first != second || first == 0.25 {
		t.Fatalf("seeded $random = %v, %v, %v", first, second, err)
	}
}

func TestJSONataErrors(t *testing.T) {
	q := testQuery()
	for expression, want := range map[string]string{
		`{% $states.input.missing %}`:     "returned nothing (undefined)",
		`{% $states.input.name + 1 %}`:    "failed",
		`{% $states.input.name + %}`:      "is not valid",
		`{% $states.result %}`:            "returned nothing",
		`{% $hash("a", "CRC") %}`:         "does not support the algorithm",
		`{% $partition([1], 0) %}`:        "chunk size",
		`{% $range(0, 5, -1) %}`:          "step",
		`{% $states.errorOutput.Error %}`: "returned nothing",
	} {
		_, err := q.Eval(expression)
		var failure *queryError
		if err == nil || !strings.Contains(err.Error(), want) || !asQueryError(err, &failure) {
			t.Errorf("%s: err = %v, want %q", expression, err, want)
		}
	}
}

func asQueryError(err error, target **queryError) bool {
	q, ok := err.(*queryError)
	*target = q
	return ok
}

func TestJSONataTemplate(t *testing.T) {
	q := testQuery()
	got, err := q.Template(Object{
		"literal": "$notEvaluated",
		"nested":  Object{"name": "{% $states.input.name %}", "list": []any{1.0, "{% $limit %}"}},
		" padded": "{% 1 %} ",
	})
	want := Object{"literal": "$notEvaluated", "nested": Object{"name": "Ada", "list": []any{1.0, 2.0}}, " padded": "{% 1 %} "}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("template = %#v, %v", got, err)
	}
	if _, err := q.Template(Object{"gone": "{% $states.input.absent %}"}); err == nil {
		t.Fatal("an undefined field should fail")
	}
}

func TestIsExpression(t *testing.T) {
	for text, want := range map[string]bool{"{% 1 %}": true, "{%%}": true, " {% 1 %}": false, "{% 1 %} ": false, "{% 1": false, "%}{%": false, "plain": false} {
		if IsExpression(text) != want {
			t.Errorf("IsExpression(%q) = %v", text, !want)
		}
	}
}
