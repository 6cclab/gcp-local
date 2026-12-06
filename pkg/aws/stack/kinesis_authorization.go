package stack

import "context"

// kinesisStream names the stream of a GetRecords call, which carries only a
// shard iterator, so that the stream's resource policy applies to it.
func (a iamAuthorization) kinesisStream(ctx context.Context, fields map[string]any) {
	iterator, _ := fields["ShardIterator"].(string)
	if existing, _ := fields["StreamARN"].(string); iterator == "" || existing != "" {
		return
	}
	resolver, ok := a.stack.services["kinesis"].(interface {
		AuthorizationStream(context.Context, string) (string, error)
	})
	if !ok {
		return
	}
	if arn, err := resolver.AuthorizationStream(ctx, iterator); err == nil {
		fields["StreamARN"] = arn
	}
}
