package protocol

import "context"

type authorizationKey struct{}

// Authorizer receives the operation name and its decoded request input.
type Authorizer func(context.Context, string, any) error

func WithAuthorizer(ctx context.Context, authorize Authorizer) context.Context {
	return context.WithValue(ctx, authorizationKey{}, authorize)
}

func Authorize(ctx context.Context, operation string, input any) error {
	authorize, _ := ctx.Value(authorizationKey{}).(Authorizer)
	if authorize == nil {
		return nil
	}
	return authorize(ctx, operation, input)
}

func HasAuthorizer(ctx context.Context) bool {
	authorize, _ := ctx.Value(authorizationKey{}).(Authorizer)
	return authorize != nil
}
