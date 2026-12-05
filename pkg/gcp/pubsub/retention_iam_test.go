package pubsub

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// Turning retain_acked_messages off drops what was retained.
func TestRetainAckedTurnedOff(t *testing.T) {
	e := newEmulator(t)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("jobs-sub"), Topic: topicName("jobs"), RetainAckedMessages: true})
	t0 := e.clock.Now()
	pub(e, "jobs", "a")
	e.drain("jobs-sub")
	_, err := e.client.SubscriptionAdminClient.UpdateSubscription(context.Background(), &pubsubpb.UpdateSubscriptionRequest{
		Subscription: &pubsubpb.Subscription{Name: subName("jobs-sub")},
		UpdateMask:   &fieldmaskpb.FieldMask{Paths: []string{"retain_acked_messages"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.seekTime("jobs-sub", t0); err != nil {
		t.Fatal(err)
	}
	if got := e.drain("jobs-sub"); len(got) != 0 {
		t.Errorf("retained message survived turning retention off: %v", got)
	}
}

// Schemas and snapshots take IAM policies, as topics and subscriptions do.
func TestSchemaAndSnapshotIAM(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	e.topic("jobs")
	e.sub(&pubsubpb.Subscription{Name: subName("jobs-sub"), Topic: topicName("jobs")})
	e.snapshot("snap", "jobs-sub")
	c := e.schemaClient()
	e.createSchema(c, "orders", pubsubpb.Schema_AVRO, avroV1)
	for _, resource := range []string{schemaName("orders"), snapName("snap")} {
		p, err := e.client.TopicAdminClient.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: resource})
		if err != nil {
			t.Fatalf("get %s: %v", resource, err)
		}
		p.Bindings = []*iampb.Binding{{Role: "roles/pubsub.viewer", Members: []string{"user:ann@example.com"}}}
		if _, err := e.client.TopicAdminClient.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: resource, Policy: p}); err != nil {
			t.Fatalf("set %s: %v", resource, err)
		}
		res, err := http.Get(e.srv.URL + "/v1/" + resource + ":getIamPolicy")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(body), "roles/pubsub.viewer") {
			t.Errorf("REST GET getIamPolicy %s: %d %s", resource, res.StatusCode, body)
		}
	}
	if _, err := e.client.TopicAdminClient.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: schemaName("missing")}); status.Code(err) != codes.NotFound {
		t.Errorf("missing schema: %v", err)
	}
}
