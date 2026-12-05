package awslocal

import "context"

type ForwardedCall struct {
	Service, SourceARN string
	EncryptionContext  map[string]string
}

type forwardedCallKey struct{}

func WithForwardedCall(ctx context.Context, call ForwardedCall) context.Context {
	return context.WithValue(ctx, forwardedCallKey{}, call)
}

func ForwardedCallFrom(ctx context.Context) (ForwardedCall, bool) {
	call, ok := ctx.Value(forwardedCallKey{}).(ForwardedCall)
	return call, ok
}
