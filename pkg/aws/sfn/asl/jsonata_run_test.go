package asl

import (
	"reflect"
	"testing"
	"time"
)

type stubTask struct{ result Result }

func (t stubTask) Poll(time.Time) (Result, bool) { return t.result, true }
func (t stubTask) Cancel()                       {}

// execute runs a machine to the end on a stepped clock. Tasks answer from the
// stub: arn:double returns n*2, arn:fail fails with Custom.
func execute(t *testing.T, raw, input string, sent *[]any) Result {
	t.Helper()
	definition, diagnostics := Parse(raw)
	if len(diagnostics) > 0 {
		t.Fatalf("definition: %v", diagnostics)
	}
	hooks := &Hooks{
		Random: func() float64 { return .5 }, UUID: func() string { return "id" },
		StartTask: func(resource, _ string, in any, _, _ time.Duration, _ time.Time, _ func(string, Object)) Task {
			if sent != nil {
				*sent = append(*sent, in)
			}
			if resource == "arn:fail" {
				return stubTask{Result{Failure: &Failure{"Custom", "boom"}}}
			}
			n, _ := in.(Object)["n"].(float64)
			return stubTask{Result{Value: Object{"n": n * 2}}}
		},
	}
	run := NewRun(definition, parseJSON(t, input), Object{"Execution": Object{"Name": "run"}}, hooks)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for range 100 {
		run.Step(now)
		if result, done := run.Result(); done {
			return result
		}
		now = now.Add(time.Second)
	}
	t.Fatal("machine did not finish")
	return Result{}
}

func TestJSONataStates(t *testing.T) {
	const doubling = `{"QueryLanguage":"JSONata","StartAt":"Prepare","States":{
 "Prepare":{"Type":"Pass","Assign":{"base":"{% $states.input.n %}","note":"fixed"},"Output":{"n":"{% $states.input.n + 1 %}"},"Next":"Call"},
 "Call":{"Type":"Task","Resource":"arn:double","Arguments":{"n":"{% $states.input.n %}","base":"{% $base %}"},
  "Assign":{"doubled":"{% $states.result.n %}"},"Output":{"result":"{% $states.result.n %}","base":"{% $base %}","note":"{% $note %}"},"Next":"Pick"},
 "Pick":{"Type":"Choice","Choices":[{"Condition":"{% $doubled > 10 %}","Next":"Big","Output":{"size":"big","doubled":"{% $doubled %}"}}],"Default":"Small"},
 "Big":{"Type":"Succeed"},
 "Small":{"Type":"Pass","Output":"{% $merge([$states.input, {\"size\": \"small\"}]) %}","End":true}
}}`
	var sent []any
	result := execute(t, doubling, `{"n":2}`, &sent)
	if want := parseJSON(t, `{"result":6,"base":2,"note":"fixed","size":"small"}`); result.Failure != nil || !reflect.DeepEqual(result.Value, want) {
		t.Fatalf("small = %+v", result)
	}
	if want := []any{parseJSON(t, `{"n":3,"base":2}`)}; !reflect.DeepEqual(sent, want) {
		t.Fatalf("task input = %v", sent)
	}
	result = execute(t, doubling, `{"n":9}`, nil)
	if want := parseJSON(t, `{"size":"big","doubled":20}`); result.Failure != nil || !reflect.DeepEqual(result.Value, want) {
		t.Fatalf("big = %+v", result)
	}
}

func TestJSONataTaskWithoutArgumentsSendsInput(t *testing.T) {
	var sent []any
	result := execute(t, `{"QueryLanguage":"JSONata","StartAt":"A","States":{"A":{"Type":"Task","Resource":"arn:double","End":true}}}`, `{"n":4}`, &sent)
	if result.Failure != nil || !reflect.DeepEqual(sent, []any{parseJSON(t, `{"n":4}`)}) || !reflect.DeepEqual(result.Value, parseJSON(t, `{"n":8}`)) {
		t.Fatalf("result = %+v, sent = %v", result, sent)
	}
}

func TestJSONataErrorsAreCatchable(t *testing.T) {
	const definition = `{"QueryLanguage":"JSONata","StartAt":"Break","States":{
 "Break":{"Type":"Pass","Output":"{% $states.input.missing %}","Next":"Done"},
 "Done":{"Type":"Succeed"}}}`
	result := execute(t, definition, `{}`, nil)
	if result.Failure == nil || result.Failure.Error != "States.QueryEvaluationError" {
		t.Fatalf("result = %+v", result)
	}

	const caught = `{"QueryLanguage":"JSONata","StartAt":"Break","States":{
 "Break":{"Type":"Task","Resource":"arn:double","Arguments":{"n":"{% $states.input.missing %}"},
  "Catch":[{"ErrorEquals":["States.QueryEvaluationError"],"Next":"Done","Assign":{"why":"{% $states.errorOutput.Error %}"},"Output":{"caught":"{% $states.errorOutput.Error %}"}}],"Next":"Done"},
 "Done":{"Type":"Pass","Output":{"caught":"{% $states.input.caught %}","why":"{% $why %}"},"End":true}}}`
	result = execute(t, caught, `{}`, nil)
	if want := parseJSON(t, `{"caught":"States.QueryEvaluationError","why":"States.QueryEvaluationError"}`); result.Failure != nil || !reflect.DeepEqual(result.Value, want) {
		t.Fatalf("caught = %+v", result)
	}

	const catchError = `{"QueryLanguage":"JSONata","StartAt":"Call","States":{
 "Call":{"Type":"Task","Resource":"arn:fail","Catch":[{"ErrorEquals":["Custom"],"Next":"Done"}],"Next":"Done"},
 "Done":{"Type":"Succeed"}}}`
	result = execute(t, catchError, `{"keep":1}`, nil)
	if want := parseJSON(t, `{"Error":"Custom","Cause":"boom"}`); result.Failure != nil || !reflect.DeepEqual(result.Value, want) {
		t.Fatalf("default catch output = %+v", result)
	}
}

func TestJSONataFailChoiceAndWait(t *testing.T) {
	result := execute(t, `{"QueryLanguage":"JSONata","StartAt":"F","States":{"F":{"Type":"Fail","Error":"{% 'E' & $states.input.code %}","Cause":"{% $states.input.why %}"}}}`, `{"code":"7","why":"because"}`, nil)
	if result.Failure == nil || *result.Failure != (Failure{"E7", "because"}) {
		t.Fatalf("fail = %+v", result)
	}
	result = execute(t, `{"QueryLanguage":"JSONata","StartAt":"C","States":{"C":{"Type":"Choice","Choices":[{"Condition":"{% $states.input.x %}","Next":"S"}]},"S":{"Type":"Succeed"}}}`, `{"x":1}`, nil)
	if result.Failure == nil || result.Failure.Error != "States.QueryEvaluationError" {
		t.Fatalf("non-boolean condition = %+v", result)
	}
	result = execute(t, `{"QueryLanguage":"JSONata","StartAt":"C","States":{"C":{"Type":"Choice","Choices":[{"Condition":false,"Next":"S"}]},"S":{"Type":"Succeed"}}}`, `{}`, nil)
	if result.Failure == nil || result.Failure.Error != "States.NoChoiceMatched" {
		t.Fatalf("no match = %+v", result)
	}
	result = execute(t, `{"QueryLanguage":"JSONata","StartAt":"W","States":{"W":{"Type":"Wait","Seconds":"{% $states.input.s %}","Output":"{% $now() %}","End":true}}}`, `{"s":3}`, nil)
	if result.Failure != nil || result.Value != "2026-01-01T00:00:03.000Z" {
		t.Fatalf("wait = %+v", result)
	}
}

func TestJSONataMapAndParallel(t *testing.T) {
	const definition = `{"QueryLanguage":"JSONata","StartAt":"Each","States":{
 "Each":{"Type":"Map","Items":"{% $states.input.items %}","MaxConcurrency":"{% 2 %}","ItemSelector":{"n":"{% $states.context.Map.Item.Value %}","i":"{% $states.context.Map.Item.Index %}"},
  "ItemProcessor":{"StartAt":"Go","States":{"Go":{"Type":"Pass","Output":"{% $states.input.n * 10 + $states.input.i %}","End":true}}},
  "Output":{"values":"{% $states.result %}"},"Next":"Both"},
 "Both":{"Type":"Parallel","Arguments":{"v":"{% $sum($states.input.values) %}"},
  "Branches":[{"StartAt":"A","States":{"A":{"Type":"Pass","Output":"{% $states.input.v %}","End":true}}},{"StartAt":"B","States":{"B":{"Type":"Pass","Output":"{% $states.input.v * 2 %}","End":true}}}],
  "Output":"{% $states.result %}","End":true}}}`
	result := execute(t, definition, `{"items":[1,2,3]}`, nil)
	if want := parseJSON(t, `[63,126]`); result.Failure != nil || !reflect.DeepEqual(result.Value, want) {
		t.Fatalf("result = %+v", result)
	}
}

func TestJSONataNullsSurvive(t *testing.T) {
	result := execute(t, `{"QueryLanguage":"JSONata","StartAt":"A","States":{"A":{"Type":"Pass","Assign":{"x":null},"Next":"B"},"B":{"Type":"Pass","Output":{"in":"{% $states.input.a %}","var":"{% $x %}","isNull":"{% $states.input.a = null %}"},"End":true}}}`, `{"a":null}`, nil)
	if want := parseJSON(t, `{"in":null,"var":null,"isNull":true}`); result.Failure != nil || !reflect.DeepEqual(result.Value, want) {
		t.Fatalf("nulls = %+v, %v", result, result.Failure)
	}
}

func TestStateLanguageOverridesMachine(t *testing.T) {
	const definition = `{"StartAt":"Old","States":{
 "Old":{"Type":"Pass","Parameters":{"v.$":"$.a"},"Next":"New"},
 "New":{"Type":"Pass","QueryLanguage":"JSONata","Output":{"v":"{% $states.input.v + 1 %}"},"End":true}}}`
	result := execute(t, definition, `{"a":1}`, nil)
	if want := parseJSON(t, `{"v":2}`); result.Failure != nil || !reflect.DeepEqual(result.Value, want) {
		t.Fatalf("mixed = %+v", result)
	}
}
