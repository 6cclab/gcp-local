package awslocal

import (
	"context"
	"fmt"
)

// RequestReceiver handles invocations whose caller needs a response.
type RequestReceiver interface {
	InvokeTarget(context.Context, string, []byte) ([]byte, error)
}

// Invoke sends a synchronous invocation to the service named in arn.
func (t *Targets) Invoke(ctx context.Context, arn string, payload []byte) ([]byte, error) {
	a, err := ParseARN(arn)
	if err != nil {
		return nil, err
	}
	t.mu.RLock()
	target, ok := t.receivers[a.Service].(RequestReceiver)
	t.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("can't invoke %s: no synchronous target for %s", arn, a.Service)
	}
	return target.InvokeTarget(ctx, arn, payload)
}
