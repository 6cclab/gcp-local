package template

import (
	"reflect"
	"strings"
	"testing"
)

func TestIntrinsics(t *testing.T) {
	tmpl := &Template{
		Conditions: Object{"Always": true, "Never": false, "ViaRef": Object{"Condition": "Always"}},
		Mappings:   Object{"Colors": Object{"top": Object{"leaf": "blue"}}},
	}
	env := Environment{Template: tmpl, Parameters: Object{"Param": "value"}, Pseudo: Object{"AWS::Region": "us-east-1"}, Resources: map[string]Value{
		"Queue": {Ref: "url", Attributes: Object{"Arn": "arn"}},
	}, Import: func(name string) (string, error) { return "export:" + name, nil }, Dynamic: func(kind, key string) (string, error) { return kind + "=" + key, nil }}
	for _, test := range []struct {
		name, short, long string
		want              any
	}{
		{"Ref", "!Ref Param", `{"Ref":"Param"}`, "value"},
		{"GetAtt dotted", "!GetAtt Queue.Arn", `{"Fn::GetAtt":"Queue.Arn"}`, "arn"},
		{"GetAtt list", "!GetAtt [Queue, Arn]", `{"Fn::GetAtt":["Queue","Arn"]}`, "arn"},
		{"Sub string", `!Sub 'x-${Queue.Arn}-${AWS::Region}-${!literal}'`, `{"Fn::Sub":"x-${Queue.Arn}-${AWS::Region}-${!literal}"}`, "x-arn-us-east-1-${literal}"},
		{"Sub list", `!Sub ['x-${key}', {key: !Ref Param}]`, `{"Fn::Sub":["x-${key}",{"key":{"Ref":"Param"}}]}`, "x-value"},
		{"Join", "!Join [':', [a, b]]", `{"Fn::Join":[":",["a","b"]]}`, "a:b"},
		{"Select", "!Select [1, [a, b]]", `{"Fn::Select":[1,["a","b"]]}`, "b"},
		{"Split", "!Split [':', 'a::b']", `{"Fn::Split":[":","a::b"]}`, []any{"a", "", "b"}},
		{"If", "!If [Always, yes, !Ref Missing]", `{"Fn::If":["Always","yes",{"Ref":"Missing"}]}`, "yes"},
		{"Equals", "!Equals [a, a]", `{"Fn::Equals":["a","a"]}`, true},
		{"And", "!And [!Condition Always, !Condition Never]", `{"Fn::And":[{"Condition":"Always"},{"Condition":"Never"}]}`, false},
		{"Or", "!Or [!Condition Always, !Condition Never]", `{"Fn::Or":[{"Condition":"Always"},{"Condition":"Never"}]}`, true},
		{"Not", "!Not [!Condition Never]", `{"Fn::Not":[{"Condition":"Never"}]}`, true},
		{"FindInMap", "!FindInMap [Colors, top, leaf]", `{"Fn::FindInMap":["Colors","top","leaf"]}`, "blue"},
		{"Base64", "!Base64 hello", `{"Fn::Base64":"hello"}`, "aGVsbG8="},
		{"Cidr", "!Cidr [10.0.0.0/24, 2, 6]", `{"Fn::Cidr":["10.0.0.0/24",2,6]}`, []any{"10.0.0.0/26", "10.0.0.64/26"}},
		{"GetAZs", "!GetAZs ''", `{"Fn::GetAZs":""}`, []any{"us-east-1a", "us-east-1b", "us-east-1c"}},
		{"ImportValue", "!ImportValue test", `{"Fn::ImportValue":"test"}`, "export:test"},
		{"Condition", "!Condition ViaRef", `{"Condition":"ViaRef"}`, true},
		{"NoValue", "[one, !If [Never, two, !Ref 'AWS::NoValue']]", `["one",{"Fn::If":["Never","two",{"Ref":"AWS::NoValue"}]}]`, []any{"one"}},
		{"Dynamic", "'{{resolve:ssm:/x:1}} {{resolve:ssm-secure:/z}} {{resolve:secretsmanager:test:SecretString:key}}'", `"{{resolve:ssm:/x:1}} {{resolve:ssm-secure:/z}} {{resolve:secretsmanager:test:SecretString:key}}"`, "ssm=/x:1 ssm-secure=/z secretsmanager=test:SecretString:key"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, body := range []string{test.short, test.long} {
				parsed, err := Parse("Resources: {R: {Type: 'AWS::SQS::Queue'}}\nOutputs:\n  Out:\n    Value: " + body + "\n")
				if err != nil {
					t.Fatal(err)
				}
				got, err := env.Eval(parsed.Outputs["Out"].Value)
				if err != nil || !reflect.DeepEqual(got, test.want) {
					t.Errorf("%s = %#v, %v, want %#v", body, got, err, test.want)
				}
			}
		})
	}
}

func TestParameters(t *testing.T) {
	tmpl, err := Parse(`
Parameters:
  String:
    Type: String
    Default: abc
    AllowedValues: [abc, abcd]
    AllowedPattern: 'ab[c-z]+'
    MinLength: 3
    MaxLength: 4
    NoEcho: true
  Number: {Type: Number, Default: 3, MinValue: 2, MaxValue: 5}
  Numbers: {Type: 'List<Number>', Default: '1, 2.5'}
  List: {Type: CommaDelimitedList, Default: 'x, y'}
  EC2: {Type: 'AWS::EC2::VPC::Id', Default: vpc-name}
  Lookup: {Type: 'AWS::SSM::Parameter::Value<List<String>>', Default: /list}
Resources: {R: {Type: 'AWS::SQS::Queue'}}
`)
	if err != nil {
		t.Fatal(err)
	}
	ssm := func(name string) (string, error) {
		if name != "/list" {
			t.Fatalf("SSM name %q", name)
		}
		return "a,b", nil
	}
	values, raw, err := tmpl.Bind(nil, ssm)
	want := Object{"String": "abc", "Number": "3", "Numbers": []any{"1", "2.5"}, "List": []any{"x", "y"}, "EC2": "vpc-name", "Lookup": []any{"a", "b"}}
	if err != nil || !reflect.DeepEqual(values, want) || raw["Lookup"] != "/list" {
		t.Fatalf("Bind = %#v, %#v, %v", values, raw, err)
	}
	for _, test := range []struct{ key, value string }{{"String", "a"}, {"String", "abx"}, {"Number", "1"}, {"Number", "9"}, {"Number", "NaN"}, {"Numbers", "one,two"}, {"Unknown", "value"}} {
		t.Run(test.key+test.value, func(t *testing.T) {
			if _, _, err := tmpl.Bind(map[string]string{test.key: test.value}, ssm); err == nil {
				t.Fatal("invalid parameter accepted")
			}
		})
	}
	for _, p := range []Object{{"AllowedPattern": "abc"}, {"MinLength": 3}, {"MaxLength": 1}} {
		if err := validateValue(p, "xx", false); err == nil {
			t.Errorf("constraint %v accepted invalid string", p)
		}
	}
}

func TestGraph(t *testing.T) {
	for _, test := range []struct {
		name, body, wantError string
		levels                [][]string
	}{
		{"parallel", `
Resources:
  A: {Type: T}
  B: {Type: T}
  C: {Type: T, Properties: {Name: !Ref A}}
  D: {Type: T, Properties: {Name: !GetAtt B.Value}}
  E: {Type: T, DependsOn: [D], Properties: {Name: !Sub '${C}-${!A}'}}
`, "", [][]string{{"A", "B"}, {"C", "D"}, {"E"}}},
		{"cycle", `Resources: {A: {Type: T, DependsOn: B}, B: {Type: T, Properties: {Name: !Ref A}}}`, "Circular dependency between resources", nil},
		{"unresolved", `Resources: {A: {Type: T, DependsOn: B}}`, "Unresolved resource dependencies", nil},
		{"transform", "Transform: AWS::Serverless-2016-10-31\nResources: {A: {Type: T}}", "aws-local doesn't run transforms", nil},
		{"macro", `Resources: {A: {Type: T, Properties: {Name: {'Fn::Transform': {Name: Test}}}}}`, "aws-local doesn't run transforms", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			tmpl, err := Parse(test.body)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("Parse = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			levels, err := tmpl.Levels()
			if err != nil || !reflect.DeepEqual(levels, test.levels) {
				t.Fatalf("Levels = %v, %v", levels, err)
			}
		})
	}
}
