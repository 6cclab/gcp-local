package rest

import (
	"context"
	"encoding/json"
)

type patchBodyKey struct{}

// PatchBody returns the JSON body of a REST PATCH. It preserves explicit
// null and empty arrays, which both disappear during protobuf decoding.
func PatchBody(ctx context.Context) json.RawMessage {
	body, _ := ctx.Value(patchBodyKey{}).(*json.RawMessage)
	if body == nil {
		return nil
	}
	return *body
}
