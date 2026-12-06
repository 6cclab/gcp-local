package providers

import (
	"context"
	"fmt"
)

// AWS::Lambda::EventInvokeConfig, which SAM's EventInvokeConfig makes. The
// file's name sorts after registry.go so that the entry is added after the
// registry is built.
func init() {
	registry["AWS::Lambda::EventInvokeConfig"] = lambdaEventInvokeConfig()
}

func lambdaEventInvokeConfig() Provider {
	target := func(_ State, p Object) Object {
		return Object{"FunctionName": p["FunctionName"], "Qualifier": p["Qualifier"]}
	}
	put := func(_ context.Context, _ string, p Object) Object {
		return pick(p, "FunctionName Qualifier MaximumEventAgeInSeconds MaximumRetryAttempts DestinationConfig")
	}
	p := operation{service: "lambda", create: "PutFunctionEventInvokeConfig", read: "GetFunctionEventInvokeConfig", remove: "DeleteFunctionEventInvokeConfig",
		build: put, target: target,
		result: func(_ context.Context, name string, p, _ Object) State {
			return state(name, fmt.Sprintf("%s|%s", str(p, "FunctionName"), str(p, "Qualifier")), nil)
		},
	}.provider()
	p.ReplaceOn = []string{"FunctionName", "Qualifier"}
	p.Update = func(ctx context.Context, c Client, s State, _, next Object) (State, error) {
		_, err := c.Call(ctx, "lambda", "PutFunctionEventInvokeConfig", put(ctx, s.Name, next))
		return s, err
	}
	return p
}
