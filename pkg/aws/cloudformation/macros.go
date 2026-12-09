package cloudformation

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/cloudformation/providers"
	"github.com/6cclab/stackyard/pkg/aws/cloudformation/template"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Macros. An AWS::CloudFormation::Macro resource registers a Lambda function
// under a name, in its account and region. A template's Transform (or an
// Fn::Transform) with that name sends the function the fragment and uses the
// fragment it answers with. The registration is the resource itself: the
// macros of an account and region are the Macro resources of its stacks.

const macroKind = "AWS::CloudFormation::Macro"

// macroProvider stores the registration. Nothing outside the stack knows
// about it until a template names the macro.
func macroProvider() providers.Provider {
	return providers.Provider{
		NameProperty: "Name",
		ReplaceOn:    []string{"Name"},
		Create: func(_ context.Context, _ providers.Client, name string, p providers.Object) (providers.State, error) {
			if template.String(p["FunctionName"]) == "" {
				return providers.State{}, fmt.Errorf("Properties validation failed for resource %s: required key [FunctionName] not found", name)
			}
			return providers.State{Name: name, Value: template.Value{Ref: name}}, nil
		},
		Update: func(_ context.Context, _ providers.Client, state providers.State, _, _ providers.Object) (providers.State, error) {
			return state, nil
		},
		Delete: func(context.Context, providers.Client, providers.State, providers.Object) error { return nil },
	}
}

// findMacro returns the function a macro name is registered to.
func (s *Service) findMacro(c protocol.Caller, name string) (string, bool) {
	records, err := s.records(c)
	if err != nil {
		return "", false
	}
	for _, r := range records {
		if r.View.StackStatus == "DELETE_COMPLETE" {
			continue
		}
		for _, id := range template.Keys(r.Resources) {
			v := r.Resources[id]
			if v.Kind == macroKind && template.String(v.Properties["Name"]) == name {
				return template.String(v.Properties["FunctionName"]), true
			}
		}
	}
	return "", false
}

type macroEvent struct {
	Region                  string          `json:"region"`
	AccountId               string          `json:"accountId"`
	Fragment                any             `json:"fragment"`
	TransformId             string          `json:"transformId"`
	Params                  template.Object `json:"params"`
	RequestId               string          `json:"requestId"`
	TemplateParameterValues template.Object `json:"templateParameterValues"`
}

type macroReply struct {
	RequestId    string `json:"requestId"`
	Status       string `json:"status"`
	Fragment     any    `json:"fragment"`
	ErrorMessage string `json:"errorMessage"`
}

// macro invokes the function a macro name is registered to.
func (s *Service) macro(ctx context.Context, name string, call template.MacroCall) (any, error) {
	c := protocol.CallerFrom(ctx)
	id := c.Account + "::" + name
	function, ok := s.findMacro(c, name)
	if !ok {
		return nil, fmt.Errorf("Transform %s cannot be found.", id)
	}
	// The fragment is JSON, the way Lambda receives it.
	fragment, err := roundTrip(call.Fragment)
	if err != nil {
		return nil, err
	}
	event := macroEvent{Region: c.Region, AccountId: c.Account, Fragment: fragment, TransformId: id, Params: call.Params,
		RequestId: s.token(), TemplateParameterValues: call.Values}
	if event.Params == nil {
		event.Params = template.Object{}
	}
	if event.TemplateParameterValues == nil {
		event.TemplateParameterValues = template.Object{}
	}
	payload, err := roundTrip(event)
	if err != nil {
		return nil, err
	}
	out, err := s.client.Call(ctx, "lambda", "Invoke", providers.Object{"FunctionName": function, "Payload": payload})
	if err != nil {
		return nil, fmt.Errorf("Transform %s failed with: %s", id, protocol.AsError(err).Message)
	}
	if failure := template.String(out["FunctionError"]); failure != "" {
		return nil, fmt.Errorf("Transform %s failed with: the Lambda function returned an error (%s)", id, failure)
	}
	data, err := json.Marshal(out["Payload"])
	if err != nil {
		return nil, err
	}
	var reply macroReply
	if err := json.Unmarshal(data, &reply); err != nil {
		return nil, fmt.Errorf("Transform %s failed with: the function's response isn't valid JSON", id)
	}
	if !strings.EqualFold(reply.Status, "success") {
		message := reply.ErrorMessage
		if message == "" {
			message = "the macro returned status " + reply.Status
		}
		return nil, fmt.Errorf("Transform %s failed with: %s", id, message)
	}
	if reply.Fragment == nil {
		return nil, fmt.Errorf("Transform %s failed with: the response has no fragment", id)
	}
	return reply.Fragment, nil
}

func roundTrip(v any) (any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	err = json.Unmarshal(data, &out)
	return out, err
}
