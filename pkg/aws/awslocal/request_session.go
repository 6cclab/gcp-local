package awslocal

import "context"

type requestSessionKey struct{}

type requestSession struct {
	accessKey string
	session   Session
}

// WithRequestSession preserves the session restrictions read with the caller.
func WithRequestSession(ctx context.Context, accessKey string, session Session) context.Context {
	return context.WithValue(ctx, requestSessionKey{}, requestSession{accessKey: accessKey, session: session})
}

// RequestSession returns restrictions only for the matching caller.
func RequestSession(ctx context.Context, accessKey string) (Session, bool) {
	snapshot, ok := ctx.Value(requestSessionKey{}).(requestSession)
	return snapshot.session, ok && snapshot.accessKey == accessKey
}
