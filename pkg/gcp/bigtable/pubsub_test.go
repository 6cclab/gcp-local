package bigtable

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	psclient "cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/bigtableadmin/v2"

	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
)

type observedBigtable struct {
	*Service
	writes chan error
}

func (b observedBigtable) WritePubSubRow(ctx context.Context, table, profile, key string, at time.Time, data []byte, metadata map[string]string) error {
	err := b.Service.WritePubSubRow(ctx, table, profile, key, at, data, metadata)
	b.writes <- err
	return err
}

func TestPubSubSubscriptionWritesBigtable(t *testing.T) {
	e, table, admin := rowsEnv(t, t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, family := range []string{"data", "pubsub_metadata"} {
		if err := admin.CreateColumnFamily(ctx, "events", family); err != nil {
			t.Fatal(err)
		}
	}
	const profile = "pubsub-writes"
	if _, err := e.rest().Projects.Instances.AppProfiles.Create(instance, &bigtableadmin.AppProfile{
		SingleClusterRouting: &bigtableadmin.SingleClusterRouting{ClusterId: "rows-db1-c1"},
	}).AppProfileId(profile).Do(); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1800000000, 123000000).UTC()
	ps, err := pubsub.Open(t.TempDir(), func() time.Time { return at })
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	writes := make(chan error, 1)
	ps.SetBigtable(observedBigtable{e.svc, writes})
	h, err := ps.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	defer srv.Close()
	t.Setenv("PUBSUB_EMULATOR_HOST", strings.TrimPrefix(srv.URL, "http://"))
	client, err := psclient.NewClient(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	const topic = "projects/" + project + "/topics/events"
	const subscription = "projects/" + project + "/subscriptions/events-bigtable"
	if _, err := client.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.SubscriptionAdminClient.CreateSubscription(ctx, &pubsubpb.Subscription{Name: subscription, Topic: topic,
		BigtableConfig: &pubsubpb.BigtableConfig{Table: instance + "/tables/events", AppProfileId: profile, WriteMetadata: true},
	}); err != nil {
		t.Fatal(err)
	}
	res, err := client.TopicAdminClient.Publish(ctx, &pubsubpb.PublishRequest{Topic: topic,
		Messages: []*pubsubpb.PubsubMessage{{Data: []byte("order"), Attributes: map[string]string{"region": "eu"}, OrderingKey: "shop"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-writes:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("Bigtable write did not arrive")
	}
	id := res.MessageIds[0]
	row, err := table.ReadRow(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(row["data"]) != 1 || row["data"][0].Column != "data:" || string(row["data"][0].Value) != "order" || !row["data"][0].Timestamp.Time().Equal(at) {
		t.Fatalf("data cells: %v", row["data"])
	}
	metadata := map[string]string{}
	for _, cell := range row["pubsub_metadata"] {
		metadata[strings.TrimPrefix(cell.Column, "pubsub_metadata:")] = string(cell.Value)
	}
	if metadata["message_id"] != id || metadata["subscription_name"] != subscription || metadata["publish_time"] != at.Format(time.RFC3339Nano) ||
		metadata["attributes"] != `{"ordering_key":"shop","region":"eu"}` {
		t.Fatalf("metadata cells: %v", metadata)
	}
}
