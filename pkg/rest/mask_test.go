package rest

import (
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestApplyMask(t *testing.T) {
	dst := &pubsubpb.Subscription{Name: "n", AckDeadlineSeconds: 10, Labels: map[string]string{"a": "1"},
		PushConfig: &pubsubpb.PushConfig{PushEndpoint: "http://old", Attributes: map[string]string{"x": "y"}}}
	src := &pubsubpb.Subscription{AckDeadlineSeconds: 30, PushConfig: &pubsubpb.PushConfig{PushEndpoint: "http://new"},
		MessageRetentionDuration: durationpb.New(time.Hour)}
	if err := ApplyMask(dst, src, []string{"ack_deadline_seconds", "push_config.push_endpoint", "labels"}, "name", "topic"); err != nil {
		t.Fatal(err)
	}
	if dst.AckDeadlineSeconds != 30 || dst.PushConfig.PushEndpoint != "http://new" || dst.PushConfig.Attributes["x"] != "y" || len(dst.Labels) != 0 || dst.MessageRetentionDuration != nil {
		t.Errorf("got %v", dst)
	}
	if err := ApplyMask(dst, src, []string{"topic"}, "name", "topic"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("immutable field: %v", err)
	}
	if err := ApplyMask(dst, src, []string{"bogus"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("unknown field: %v", err)
	}
	if err := ApplyMask(dst, src, nil); status.Code(err) != codes.InvalidArgument {
		t.Errorf("empty mask: %v", err)
	}
}
