package rest

import (
	"net/http"

	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

// RegisterLocal registers selected unary methods of an API shared with a proxy.
func (h *Handler) RegisterLocal(g *grpc.Server, service grpc.ServiceDesc, sd protoreflect.ServiceDescriptor, impl any, names ...string) error {
	methods := make([]grpc.MethodDesc, 0, len(names))
	for _, name := range names {
		for _, method := range service.Methods {
			if method.MethodName == name {
				methods = append(methods, method)
				break
			}
		}
		if err := h.addAnnotated(sd.Methods().ByName(protoreflect.Name(name)), impl); err != nil {
			return err
		}
	}
	service.Methods, service.Streams = methods, nil
	g.RegisterService(&service, impl)
	return nil
}

func (h *Handler) addAnnotated(md protoreflect.MethodDescriptor, impl any) error {
	opts, _ := md.Options().(*descriptorpb.MethodOptions)
	rule, _ := proto.GetExtension(opts, annotations.E_Http).(*annotations.HttpRule)
	if rule == nil {
		return nil
	}
	return h.AddRule(md, rule, impl)
}

// Routes reports whether ServeHTTP can serve the request without reading its body.
func (h *Handler) Routes(r *http.Request) bool {
	parts, verb, err := split(r)
	if err != nil {
		return false
	}
	for _, rt := range h.routes {
		if _, ok := rt.match(parts, verb); ok && rt.httpMethod == r.Method {
			return true
		}
	}
	return false
}
