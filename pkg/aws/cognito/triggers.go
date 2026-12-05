package cognito

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// A trigger is a Lambda function the pool calls with Cognito's event JSON.
// The function answers with the same event, its response filled in.

type object = map[string]any

// event builds a trigger event.
func (s *Service) event(p *poolRecord, clientID, source, username string, request object) object {
	if request == nil {
		request = object{}
	}
	return object{
		"version":       "1",
		"triggerSource": source,
		"region":        p.region(),
		"userPoolId":    p.Pool.Id,
		"userName":      username,
		"callerContext": object{"awsSdkVersion": "aws-sdk-unknown-unknown", "clientId": clientID},
		"request":       request,
		"response":      object{},
	}
}

// trigger calls the function the pool names for a trigger and returns the
// event's response. called is false when the pool has no such trigger.
func (s *Service) trigger(ctx context.Context, p *poolRecord, name string, ev object) (resp object, called bool, err error) {
	arn := p.Pool.LambdaConfig.arn(name)
	if arn == "" {
		return nil, false, nil
	}
	if s.targets == nil {
		return nil, true, lambdaFailure(name, errors.New("aws-local has no Lambda service to call"))
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return nil, true, err
	}
	out, err := s.targets.Invoke(ctx, arn, payload)
	if err != nil {
		return nil, true, lambdaFailure(name, err)
	}
	out = bytes.TrimSpace(out)
	if len(out) == 0 || string(out) == "null" {
		resp, _ = ev["response"].(object)
		return resp, true, nil
	}
	var got object
	if err := json.Unmarshal(out, &got); err != nil {
		return nil, true, fail("InvalidLambdaResponseException", "Unrecognizable lambda output")
	}
	if r, ok := got["response"].(object); ok {
		return r, true, nil
	}
	return object{}, true, nil
}

// userAttrs is the attribute map triggers receive: the user's attributes and
// their status.
func userAttrs(u *user) object {
	out := object{}
	for k, v := range u.Attrs {
		out[k] = v
	}
	out["cognito:user_status"] = u.Status
	return out
}

func stringMap(v any) map[string]string {
	out := map[string]string{}
	m, _ := v.(object)
	for k, val := range m {
		if s, ok := val.(string); ok {
			out[k] = s
		} else if val != nil {
			out[k] = fmt.Sprint(val)
		}
	}
	return out
}

func boolOf(v any) bool { b, _ := v.(bool); return b }

func strOf(v any) string { s, _ := v.(string); return s }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
