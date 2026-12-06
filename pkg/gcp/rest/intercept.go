package rest

import (
	"context"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type observerKey struct{}

// Observer sees completed unary API calls on either transport.
type Observer func(context.Context, string, proto.Message, proto.Message, error)

func WithObserver(ctx context.Context, observer Observer) context.Context {
	return context.WithValue(ctx, observerKey{}, observer)
}

func observe(ctx context.Context, method string, in, out proto.Message, err error) {
	if observer, ok := ctx.Value(observerKey{}).(Observer); ok {
		observer(ctx, method, in, out, err)
	}
}

// NewGRPCServer creates a server that observes the same unary calls as Handler.
func NewGRPCServer() *grpc.Server {
	return grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		out, err := handler(ctx, req)
		in, _ := req.(proto.Message)
		result, _ := out.(proto.Message)
		observe(ctx, strings.Replace(strings.TrimPrefix(info.FullMethod, "/"), "/", ".", 1), in, result, err)
		return out, err
	}))
}
