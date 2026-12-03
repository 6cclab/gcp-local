package rest

import (
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// ApplyMask copies the fields named by paths (snake_case, dotted for nested
// fields) from src to dst. immutable names fields that can't be updated.
func ApplyMask(dst, src proto.Message, paths []string, immutable ...string) error {
	if len(paths) == 0 {
		return status.Error(codes.InvalidArgument, "The update_mask in the request is empty.")
	}
	for _, path := range paths {
		for _, im := range immutable {
			if path == im || strings.HasPrefix(path, im+".") {
				return status.Errorf(codes.InvalidArgument, "Field %s can't be updated.", path)
			}
		}
		if err := copyPath(dst.ProtoReflect(), src.ProtoReflect(), strings.Split(path, ".")); err != nil {
			return err
		}
	}
	return nil
}

func copyPath(dst, src protoreflect.Message, path []string) error {
	fd := dst.Descriptor().Fields().ByName(protoreflect.Name(path[0]))
	if fd == nil {
		return status.Errorf(codes.InvalidArgument, "Invalid update_mask provided in the request: unknown field %q.", path[0])
	}
	if len(path) == 1 {
		if src.Has(fd) {
			dst.Set(fd, src.Get(fd))
		} else {
			dst.Clear(fd)
		}
		return nil
	}
	if fd.Message() == nil || fd.IsList() || fd.IsMap() {
		return status.Errorf(codes.InvalidArgument, "Invalid update_mask provided in the request: %q has no subfields.", path[0])
	}
	if !src.Has(fd) {
		dst.Mutable(fd).Message().Clear(fd.Message().Fields().ByName(protoreflect.Name(path[1])))
		return nil
	}
	return copyPath(dst.Mutable(fd).Message(), src.Get(fd).Message(), path[1:])
}
