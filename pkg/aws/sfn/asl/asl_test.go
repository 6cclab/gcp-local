package asl

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func parseJSON(t *testing.T, raw string) any {
	t.Helper()
	var out any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPathsAndTemplates(t *testing.T) {
	env := Env{Input: parseJSON(t, `{"a.b":[{"x":1},{"x":2},{"x":3}],"none":null}`), Context: Object{"State": Object{"Name": "Run"}}, Vars: Object{"name": "first"}}
	for _, tc := range []struct {
		path    string
		want    any
		present bool
	}{
		{"$['a.b'][1].x", float64(2), true},
		{"$['a.b'][0:2].x", []any{float64(1), float64(2)}, true},
		{"$['a.b'][*].x", []any{float64(1), float64(2), float64(3)}, true},
		{"$['a.b'][?(@.x > 1)].x", []any{float64(2), float64(3)}, true},
		{"$['a.b'][0,2].x", []any{float64(1), float64(3)}, true},
		{"$.missing", nil, false}, {"$.none", nil, true}, {"$$.State.Name", "Run", true}, {"$name", "first", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got, present := env.Lookup(tc.path)
			if present != tc.present || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %#v, %v", got, present)
			}
		})
	}
	merged, err := Merge(env.Input, "new", Object{"ResultPath": "$.nested.result"})
	if err != nil {
		t.Fatal(err)
	}
	template := Object{"nested": []any{Object{"value.$": "$.nested.result", "name.$": "$$.State.Name"}}}
	env.Input = merged
	got, err := env.Template(template)
	if want := parseJSON(t, `{"nested":[{"name":"Run","value":"new"}]}`); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("template = %v, %v", got, err)
	}
	if _, err = Merge(nil, 1, Object{"ResultPath": "$.x"}); err == nil {
		t.Fatal("expected a result path error")
	}
}

func TestIntrinsics(t *testing.T) {
	env := Env{Random: func() float64 { return .25 }, UUID: func() string { return "fixed" }}
	for _, tc := range []struct{ expression, want string }{
		{`States.Format('Hello, {}!', 'world')`, `"Hello, world!"`},
		{`States.StringToJson('{"a":1}')`, `{"a":1}`},
		{`States.JsonToString(States.Array(1,true))`, `"[1,true]"`},
		{`States.Array()`, `[]`},
		{`States.ArrayPartition(States.Array(1,2,3),2)`, `[[1,2],[3]]`},
		{`States.ArrayContains(States.Array(1,2),2)`, `true`},
		{`States.ArrayRange(3,1,-1)`, `[3,2,1]`},
		{`States.ArrayGetItem(States.Array('x','y'),1)`, `"y"`},
		{`States.ArrayLength(States.Array(1,2))`, `2`},
		{`States.ArrayUnique(States.Array(1,2,1))`, `[1,2]`},
		{`States.Base64Encode('abc')`, `"YWJj"`},
		{`States.Base64Decode('YWJj')`, `"abc"`},
		{`States.Hash('abc','MD5')`, `"900150983cd24fb0d6963f7d28e17f72"`},
		{`States.JsonMerge(States.StringToJson('{"x":{"a":1}}'),States.StringToJson('{"x":{"b":2}}'),false)`, `{"x":{"b":2}}`},
		{`States.MathRandom(10,20)`, `12`},
		{`States.MathAdd(2,3)`, `5`},
		{`States.StringSplit('a,b;c',',;')`, `["a","b","c"]`},
		{`States.UUID()`, `"fixed"`},
		{`States.ArrayGetItem(States.Array(),1)`, ""},
		{`States.ArrayRange(0,1000,1)`, ""},
	} {
		t.Run(tc.expression, func(t *testing.T) {
			got, err := env.Eval(tc.expression)
			if tc.want == "" {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if want := parseJSON(t, tc.want); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %#v, %v, want %#v", got, err, want)
			}
		})
	}
}

func TestChoice(t *testing.T) {
	env := Env{Input: parseJSON(t, `{"a":2,"b":3,"none":null,"s":"cat","bool":true,"ts":"2025-01-01T00:00:00Z","later":"2025-01-02T00:00:00Z"}`)}
	for _, tc := range []struct {
		rule string
		want bool
	}{
		{`{"Variable":"$.a","NumericEquals":2}`, true},
		{`{"Variable":"$.a","NumericLessThanPath":"$.b"}`, true},
		{`{"Variable":"$.a","NumericGreaterThanEqualsPath":"$.b"}`, false},
		{`{"Variable":"$.s","StringGreaterThan":"bat"}`, true},
		{`{"Variable":"$.s","StringMatches":"c*t"}`, true},
		{`{"Variable":"$.ts","TimestampLessThanEqualsPath":"$.later"}`, true},
		{`{"Variable":"$.bool","BooleanEqualsPath":"$.bool"}`, true},
		{`{"Variable":"$.none","IsNull":true}`, true},
		{`{"Variable":"$.missing","IsNull":true}`, false},
		{`{"Variable":"$.missing","IsPresent":false}`, true},
		{`{"Variable":"$.a","IsNumeric":true}`, true},
		{`{"Variable":"$.s","IsString":true}`, true},
		{`{"Variable":"$.ts","IsTimestamp":true}`, true},
		{`{"Variable":"$.bool","IsBoolean":true}`, true},
		{`{"And":[{"Variable":"$.a","IsPresent":true},{"Not":{"Variable":"$.a","IsNull":true}}]}`, true},
		{`{"Or":[{"Variable":"$.a","IsNull":true},{"Variable":"$.none","IsNull":true}]}`, true},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			if got := env.Choice(parseJSON(t, tc.rule).(Object)); got != tc.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestRetryAndCatch(t *testing.T) {
	for _, tc := range []struct {
		rule    string
		attempt int
		want    time.Duration
		retry   bool
	}{
		{`{}`, 0, time.Second, true}, {`{}`, 2, 4 * time.Second, true}, {`{}`, 3, 0, false},
		{`{"IntervalSeconds":2,"BackoffRate":3,"MaxDelaySeconds":4}`, 1, 4 * time.Second, true},
		{`{"IntervalSeconds":2,"JitterStrategy":"FULL"}`, 1, time.Second, true},
		{`{"MaxAttempts":0}`, 0, 0, false},
	} {
		delay, retry := RetryDelay(parseJSON(t, tc.rule).(Object), tc.attempt, func() float64 { return .25 })
		if delay != tc.want || retry != tc.retry {
			t.Errorf("%s attempt %d = %v, %v", tc.rule, tc.attempt, delay, retry)
		}
	}
	for _, tc := range []struct {
		pattern, code string
		want          bool
	}{
		{"States.ALL", "States.Runtime", false}, {"States.ALL", "States.Timeout", true},
		{"States.TaskFailed", "States.Timeout", false}, {"States.TaskFailed", "Custom", true},
		{"States.Permissions", "States.Permissions", true}, {"Custom", "Other", false},
	} {
		if got := MatchError(Object{"ErrorEquals": []any{tc.pattern}}, tc.code); got != tc.want {
			t.Errorf("%s vs %s = %v", tc.pattern, tc.code, got)
		}
	}
	for _, tc := range []struct{ rule, want string }{
		{`{}`, `{"Error":"Custom","Cause":"failure"}`},
		{`{"ResultPath":null}`, `{"key":1}`},
		{`{"ResultPath":"$.failure"}`, `{"key":1,"failure":{"Error":"Custom","Cause":"failure"}}`},
	} {
		out, err := Catch(parseJSON(t, tc.rule).(Object), parseJSON(t, `{"key":1}`), &Failure{"Custom", "failure"})
		if err != nil || !reflect.DeepEqual(out, parseJSON(t, tc.want)) {
			t.Errorf("catch %s = %v, %v", tc.rule, out, err)
		}
	}
}

func TestDefinitionValidation(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`{"StartAt":"Start","States":{"Start":{"Type":"Pass","End":true}}}`, ""},
		{`{"States":{"Start":{"Type":"Pass","End":true}}}`, "These fields are required: [StartAt]"},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Pass","Next":"Missing"}}}`, "Missing 'Next' target: Missing"},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Pass","End":true},"Unused":{"Type":"Pass","End":true}}}`, "not reachable"},
		{`{"QueryLanguage":"JSONata","StartAt":"Start","States":{"Start":{"Type":"Succeed"}}}`, ""},
		{`{"QueryLanguage":"XPath","StartAt":"Start","States":{"Start":{"Type":"Succeed"}}}`, "QueryLanguage must be JSONPath or JSONata"},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Map","ItemReader":{},"ItemProcessor":{"StartAt":"A","States":{"A":{"Type":"Succeed"}}},"End":true}}}`, "only supported when ProcessorConfig.Mode is DISTRIBUTED"},
		{`{"QueryLanguage":"JSONata","StartAt":"Start","States":{"Start":{"Type":"Pass","Parameters":{"a":1},"End":true}}}`, "Parameters is not supported when QueryLanguage is JSONata"},
		{`{"QueryLanguage":"JSONata","StartAt":"Start","States":{"Start":{"Type":"Pass","OutputPath":"$.a","End":true}}}`, "OutputPath is not supported when QueryLanguage is JSONata"},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Pass","Output":{"a":1},"End":true}}}`, "Output is only supported when QueryLanguage is JSONata"},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Pass","QueryLanguage":"JSONata","Output":"{% $states.input.a + %}","End":true}}}`, "Invalid JSONata expression"},
		{`{"QueryLanguage":"JSONata","StartAt":"Start","States":{"Start":{"Type":"Pass","Output":"{% 1 ","End":true}}}`, "Invalid JSONata expression"},
		{`{"QueryLanguage":"JSONata","StartAt":"Start","States":{"Start":{"Type":"Pass","Output":"{% $states.result %}","End":true}}}`, "$states.result is only available"},
		{`{"QueryLanguage":"JSONata","StartAt":"Start","States":{"Start":{"Type":"Task","Resource":"arn:x","Arguments":"{% $states.result %}","End":true}}}`, "$states.result is only available"},
		{`{"QueryLanguage":"JSONata","StartAt":"Start","States":{"Start":{"Type":"Task","Resource":"arn:x","Output":"{% $states.result %}","Catch":[{"ErrorEquals":["States.ALL"],"Output":"{% $states.errorOutput %}","Next":"Start"}],"End":true}}}`, ""},
		{`{"QueryLanguage":"JSONata","StartAt":"Start","States":{"Start":{"Type":"Choice","Choices":[{"Variable":"$.a","BooleanEquals":true,"Next":"Start"}]}}}`, "Variable is not supported when QueryLanguage is JSONata"},
		{`{"QueryLanguage":"JSONata","StartAt":"Start","States":{"Start":{"Type":"Wait","Seconds":"{% $x %}","Next":"Done"},"Done":{"Type":"Succeed"}}}`, ""},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Map","ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED"},"StartAt":"A","States":{"A":{"Type":"Succeed"}}},"End":true}}}`, "ExecutionType must be STANDARD or EXPRESS"},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Map","ItemReader":{"Resource":"arn:aws:states:::s3:getObject","Parameters":{"Bucket":"b","Key":"k"},"ReaderConfig":{"InputType":"PARQUET"}},"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"A","States":{"A":{"Type":"Succeed"}}},"End":true}}}`, "InputType \"PARQUET\" is not supported"},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Map","ItemReader":{"Resource":"arn:aws:states:::s3:getObject","Parameters":{"Bucket":"b","Key":"k"},"ReaderConfig":{"InputType":"CSV"}},"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"A","States":{"A":{"Type":"Succeed"}}},"End":true}}}`, "CSVHeaderLocation must be FIRST_ROW or GIVEN"},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Map","ItemBatcher":{},"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"A","States":{"A":{"Type":"Succeed"}}},"End":true}}}`, "ItemBatcher needs"},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Map","Label":"bad label","ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"A","States":{"A":{"Type":"Succeed"}}},"End":true}}}`, "Label must have"},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Map","ItemReader":{"Resource":"arn:aws:states:::s3:listObjectsV2","Parameters":{"Bucket":"b"}},"ItemBatcher":{"MaxItemsPerBatch":2},"ResultWriter":{"Resource":"arn:aws:states:::s3:putObject","Parameters":{"Bucket":"b","Prefix":"p"}},"Label":"Run","ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"A","States":{"A":{"Type":"Succeed"}}},"End":true}}}`, ""},
		{`{"StartAt":"Start","States":{"Start":{"Type":"Parallel","Assign":{"x":1},"Branches":[{"StartAt":"Child","States":{"Child":{"Type":"Pass","Assign":{"x":2},"End":true}}}],"End":true}}}`, "already defined in an outer scope"},
	} {
		_, diagnostics := Parse(tc.raw)
		if tc.want == "" {
			if len(diagnostics) > 0 {
				t.Errorf("unexpected diagnostics %v", diagnostics)
			}
			continue
		}
		for _, diagnostic := range diagnostics {
			if strings.Contains(diagnostic.Message, tc.want) {
				goto matched
			}
		}
		t.Errorf("wanted %s, got %v", tc.want, diagnostics)
	matched:
	}
}
