package cloudformation_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cfn "github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/containerstest"
)

// upperMacro is a macro's Lambda function: it upper-cases every string value
// under the keys the params name, and fails when a template asks it to.
func upperMacro(t *testing.T, events chan<- map[string]any) *containerstest.Runtime {
	fake := containerstest.New()
	fake.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var event map[string]any
			if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			var copied map[string]any
			data, _ := json.Marshal(event)
			_ = json.Unmarshal(data, &copied)
			events <- copied
			params, _ := event["params"].(map[string]any)
			reply := map[string]any{"requestId": event["requestId"], "status": "success"}
			if params["Fail"] != nil {
				reply["status"], reply["errorMessage"] = "failure", "the macro refuses "+params["Fail"].(string)
			} else {
				var walk func(v any) any
				walk = func(v any) any {
					switch v := v.(type) {
					case map[string]any:
						for k, item := range v {
							if text, ok := item.(string); ok && k == params["Key"] {
								v[k] = strings.ToUpper(text)
							} else {
								v[k] = walk(item)
							}
						}
					case []any:
						for i := range v {
							v[i] = walk(v[i])
						}
					}
					return v
				}
				reply["fragment"] = walk(event["fragment"])
			}
			_ = json.NewEncoder(w).Encode(reply)
		})
	}
	return fake
}

const macroStack = `
Resources:
  Handler:
    Type: AWS::Lambda::Function
    Properties:
      Runtime: python3.13
      Handler: index.handler
      Role: arn:aws:iam::000000000000:role/example
      Code: {ZipFile: 'def handler(event, context): return event'}
  Upper:
    Type: AWS::CloudFormation::Macro
    Properties: {Name: Upper, FunctionName: !GetAtt Handler.Arn}
`

func TestMacroTransformsATemplate(t *testing.T) {
	events := make(chan map[string]any, 8)
	f := setup(t, upperMacro(t, events))
	ctx := t.Context()
	f.describe(t, f.create(t, "macros", macroStack), "CREATE_COMPLETE")

	// A top-level Transform with Parameters sends the whole template.
	expand := cfntypes.CapabilityCapabilityAutoExpand
	id := f.create(t, "shouting", `
Transform:
  Name: Upper
  Parameters: {Key: QueueName}
Parameters:
  Visibility: {Type: Number, Default: 40}
Resources:
  Queue:
    Type: AWS::SQS::Queue
    Properties: {QueueName: shouting-queue, VisibilityTimeout: !Ref Visibility}
`, expand)
	f.describe(t, id, "CREATE_COMPLETE")
	if got := f.resources(t, id)["Queue"]; !strings.HasSuffix(got, "/SHOUTING-QUEUE") {
		t.Fatalf("queue URL = %s", got)
	}
	event := <-events
	if event["transformId"] != "000000000000::Upper" || event["region"] != "us-east-1" || event["accountId"] != "000000000000" || event["requestId"] == "" {
		t.Fatalf("event = %v", event)
	}
	if values, _ := event["templateParameterValues"].(map[string]any); values["Visibility"] != "40" {
		t.Fatalf("templateParameterValues = %v", event["templateParameterValues"])
	}
	if fragment, _ := event["fragment"].(map[string]any); fragment["Resources"] == nil || fragment["Transform"] != nil {
		t.Fatalf("fragment = %v", event["fragment"])
	}
	processed := checked[*cfn.GetTemplateOutput](t)(f.client.GetTemplate(ctx, &cfn.GetTemplateInput{StackName: aws.String(id), TemplateStage: cfntypes.TemplateStageProcessed}))
	if !strings.Contains(aws.ToString(processed.TemplateBody), "SHOUTING-QUEUE") {
		t.Fatalf("processed template = %s", aws.ToString(processed.TemplateBody))
	}

	// Fn::Transform sends only the keys beside it, and its answer replaces them.
	id = f.create(t, "partial", `
Resources:
  Queue:
    Type: AWS::SQS::Queue
    Properties:
      Fn::Transform: {Name: Upper, Parameters: {Key: QueueName}}
      QueueName: partial-queue
`, expand)
	f.describe(t, id, "CREATE_COMPLETE")
	if got := f.resources(t, id)["Queue"]; !strings.HasSuffix(got, "/PARTIAL-QUEUE") {
		t.Fatalf("queue URL = %s", got)
	}
	if fragment, _ := (<-events)["fragment"].(map[string]any); len(fragment) != 1 || fragment["QueueName"] != "partial-queue" {
		t.Fatalf("Fn::Transform fragment = %v", fragment)
	}
}

func TestMacroFailureFailsTheStack(t *testing.T) {
	events := make(chan map[string]any, 8)
	f := setup(t, upperMacro(t, events))
	ctx := t.Context()
	f.describe(t, f.create(t, "macros", macroStack), "CREATE_COMPLETE")

	_, err := f.client.CreateStack(ctx, &cfn.CreateStackInput{StackName: aws.String("refused"), TemplateBody: aws.String(`
Transform: {Name: Upper, Parameters: {Fail: everything}}
Resources:
  Queue: {Type: AWS::SQS::Queue}
`), Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityAutoExpand}})
	if err == nil || !strings.Contains(err.Error(), "Transform 000000000000::Upper failed with: the macro refuses everything") {
		t.Fatalf("CreateStack error = %v", err)
	}
	_, err = f.client.CreateStack(ctx, &cfn.CreateStackInput{StackName: aws.String("unknown"), TemplateBody: aws.String(`
Transform: Missing
Resources:
  Queue: {Type: AWS::SQS::Queue}
`), Capabilities: []cfntypes.Capability{cfntypes.CapabilityCapabilityAutoExpand}})
	if err == nil || !strings.Contains(err.Error(), "Transform 000000000000::Missing cannot be found.") {
		t.Fatalf("CreateStack error = %v", err)
	}
}
