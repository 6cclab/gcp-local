package compute

import (
	"bytes"
	"context"
	"encoding/json"

	"google.golang.org/protobuf/reflect/protoreflect"

	"cloud.google.com/go/compute/apiv1/computepb"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

func (c collection[T]) patch(ctx context.Context, project, region, name string, in T) (*computepb.Operation, error) {
	return c.updateWith(project, region, name, in, true, func(dst, patch protoreflect.Message) {
		mergePatch(dst, patch)
		clearPatchFields(dst, rest.PatchBody(ctx))
	})
}

func clearPatchFields(dst protoreflect.Message, body json.RawMessage) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return
	}
	for key, value := range fields {
		fd := dst.Descriptor().Fields().ByJSONName(key)
		if fd == nil {
			fd = dst.Descriptor().Fields().ByName(protoreflect.Name(key))
		}
		if fd == nil || !dst.Has(fd) {
			continue
		}
		switch {
		case bytes.Equal(value, []byte("null")):
			dst.Clear(fd)
		case fd.IsList():
			var list []json.RawMessage
			if json.Unmarshal(value, &list) == nil && len(list) == 0 {
				dst.Clear(fd)
			}
		case fd.Message() != nil && !fd.IsMap():
			clearPatchFields(dst.Get(fd).Message(), value)
		}
	}
}
