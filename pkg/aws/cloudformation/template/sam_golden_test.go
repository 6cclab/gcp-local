package template

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The golden files in testdata/sam are what the real SAM translator
// (aws-sam-translator 1.118.0) makes of each template there; generate.sh
// remakes them. Each template here must expand to the same logical IDs and
// the same resources, apart from what differs on purpose (see comparable).

// differences lists, per template, resources that differ from the translator
// on purpose, with the reason.
var differences = map[string]map[string]string{
	"httpapi": {
		"Http":                       "aws-local doesn't add SAM's httpapi:createdBy tag to the definition of an HTTP API",
		"HttpApiGatewayDefaultStage": "aws-local doesn't add SAM's httpapi:createdBy tag to the stage of an HTTP API",
	},
}

var (
	deploymentHash = regexp.MustCompile(`Deployment[0-9a-f]{10}`)
	deploymentID   = regexp.MustCompile(`RestApi deployment id: [0-9a-f]{40}`)
)

// comparable makes a resource comparable with the translator's: aws-local
// writes ${AWS::Partition} where the translator has already filled in aws,
// and it names a function's ARN in an integration URI through a variable
// where the translator writes it into the string. The hash of a deployment
// is left out for the reason given in differences.
func comparable(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(normalizeValue(v))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(data), "${AWS::Partition}", "aws")
	return deploymentID.ReplaceAllString(deploymentHash.ReplaceAllString(text, "Deployment"), "RestApi deployment id: HASH")
}

func sortByJSON(v any) {
	items, _ := v.([]any)
	text := func(x any) string { data, _ := json.Marshal(x); return string(data) }
	slices.SortFunc(items, func(a, b any) int { return strings.Compare(text(a), text(b)) })
}

func normalizeValue(v any) any {
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = normalizeValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = normalizeValue(item)
		}
		// The statements of a resource policy are the same in any order, and so are their resources.
		if policy, ok := out["x-amazon-apigateway-policy"].(map[string]any); ok {
			for _, statement := range policy["Statement"].([]any) {
				sortByJSON(statement.(map[string]any)["Resource"])
			}
			sortByJSON(policy["Statement"])
		}
		// !GetAtt A.B and [A, B] are the same attribute.
		if get, ok := out["Fn::GetAtt"].(string); ok && len(out) == 1 {
			id, attribute, _ := strings.Cut(get, ".")
			out["Fn::GetAtt"] = []any{id, attribute}
		}
		if sub, ok := out["Fn::Sub"].([]any); ok && len(out) == 1 && len(sub) == 2 {
			text, _ := sub[0].(string)
			vars, _ := sub[1].(map[string]any)
			function, _ := vars["__FunctionArn__"].(map[string]any)
			name := ""
			if get, ok := function["Fn::GetAtt"].([]any); ok && len(get) == 2 {
				name = get[0].(string) + "." + get[1].(string)
			} else if id, ok := function["Ref"].(string); ok {
				name = id
			}
			if len(vars) == 1 && name != "" {
				return map[string]any{"Fn::Sub": strings.ReplaceAll(text, "${__FunctionArn__}", "${"+name+"}")}
			}
		}
		return out
	}
	return v
}

// firstDifference names where two values first differ.
func firstDifference(a, b any, path string) string {
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		if !ok {
			break
		}
		for _, key := range Keys(a) {
			if _, present := b[key]; !present {
				return path + "/" + key + " is only in aws-local's: " + fmt.Sprint(a[key])
			}
			if d := firstDifference(a[key], b[key], path+"/"+key); d != "" {
				return d
			}
		}
		for _, key := range Keys(b) {
			if _, present := a[key]; !present {
				return path + "/" + key + " is only in the translator's: " + fmt.Sprint(b[key])
			}
		}
		return ""
	case []any:
		b, ok := b.([]any)
		if !ok || len(a) != len(b) {
			break
		}
		for i := range a {
			if d := firstDifference(a[i], b[i], fmt.Sprintf("%s/%d", path, i)); d != "" {
				return d
			}
		}
		return ""
	}
	if fmt.Sprint(a) == fmt.Sprint(b) {
		return ""
	}
	return fmt.Sprintf("%s: aws-local has %v, the translator has %v", path, a, b)
}

func resourcesOf(t *testing.T, document string) map[string]any {
	t.Helper()
	var doc struct{ Resources map[string]any }
	if err := json.Unmarshal([]byte(document), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Resources
}

func TestSAMMatchesTheTranslator(t *testing.T) {
	templates, err := filepath.Glob("testdata/sam/*.yaml")
	if err != nil || len(templates) == 0 {
		t.Fatalf("no templates: %v", err)
	}
	for _, path := range templates {
		name := strings.TrimSuffix(filepath.Base(path), ".yaml")
		t.Run(name, func(t *testing.T) {
			source, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			golden, err := os.ReadFile(strings.TrimSuffix(path, ".yaml") + ".golden.json")
			if err != nil {
				t.Fatal(err)
			}
			processed, err := Transform(string(source), TransformOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got, want := resourcesOf(t, processed), resourcesOf(t, string(golden))
			stripped := func(resources map[string]any) map[string]any {
				out := map[string]any{}
				for id, r := range resources {
					out[deploymentHash.ReplaceAllString(id, "Deployment")] = r
				}
				return out
			}
			got, want = stripped(got), stripped(want)
			for id := range want {
				if got[id] == nil {
					t.Errorf("%s: the translator makes %s and aws-local doesn't", name, id)
				}
			}
			for id := range got {
				if want[id] == nil {
					t.Errorf("%s: aws-local makes %s and the translator doesn't", name, id)
				}
			}
			for id, resource := range want {
				if _, differs := differences[name][id]; differs || got[id] == nil {
					continue
				}
				if g, w := comparable(t, got[id]), comparable(t, resource); g != w {
					var left, right any
					_ = json.Unmarshal([]byte(g), &left)
					_ = json.Unmarshal([]byte(w), &right)
					t.Errorf("%s of %s differs from the translator's at %s", id, name, firstDifference(left, right, ""))
				}
			}
		})
	}
}
