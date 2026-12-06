package pubsub

import (
	"context"
	"encoding/json"
	"regexp"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Bigtable writes the cells of a message into one row.
type Bigtable interface {
	WritePubSubRow(ctx context.Context, table, profile, key string, published time.Time, data []byte, metadata map[string]string) error
}

var bigtableName = regexp.MustCompile(`^projects/[^/]+/instances/[^/]+/tables/[^/]+$`)

// SetBigtable connects Bigtable export subscriptions to the row service.
func (s *Service) SetBigtable(bt Bigtable) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bt = bt
	s.notifyLocked()
}

func runBigtable(ctx context.Context, j *exportJob, c *pubsubpb.BigtableConfig) exportResult {
	res := exportResult{state: stateActive}
	for _, m := range j.msgs {
		var metadata map[string]string
		if c.WriteMetadata {
			attrs, _ := json.Marshal(metadataAttributes(m.Message))
			metadata = map[string]string{
				"subscription_name": j.sub.Name,
				"message_id":        m.Message.MessageId,
				"publish_time":      m.Message.PublishTime.AsTime().Format(time.RFC3339Nano),
				"attributes":        string(attrs),
			}
		}
		err := j.bt.WritePubSubRow(ctx, c.Table, c.AppProfileId, m.Message.MessageId, m.Message.PublishTime.AsTime(), m.Message.Data, metadata)
		if err == nil {
			res.acked = append(res.acked, m.AckId)
			continue
		}
		res.nacked = append(res.nacked, m.AckId)
		switch status.Code(err) {
		case codes.NotFound:
			res.state = stateNotFound
		case codes.PermissionDenied:
			res.state = statePermissionDenied
		case codes.FailedPrecondition:
			res.state = stateAppProfileMisconfigured
		case codes.InvalidArgument:
			res.state = stateSchemaMismatch
		default:
			if res.state == stateActive {
				res.state = stateKeep
			}
		}
	}
	return res
}
