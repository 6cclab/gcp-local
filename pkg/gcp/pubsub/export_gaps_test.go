package pubsub

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
)

type captureExportFile chan []byte

func (c captureExportFile) WriteObject(_, _, _ string, r io.Reader) error {
	body, err := io.ReadAll(r)
	if err == nil {
		c <- body
	}
	return err
}

func TestStorageSubscriptionWritesProtoAvro(t *testing.T) {
	const definition = `syntax = "proto3";
package shop;
message Order {
  string id = 1;
  bytes payload = 2;
  repeated int32 counts = 3;
  optional bool paid = 4;
  message Address { string city = 1; }
  Address address = 5;
  map<int32, string> status_by_id = 6;
  uint64 serial = 7;
}`
	for _, encoding := range []pubsubpb.Encoding{pubsubpb.Encoding_JSON, pubsubpb.Encoding_BINARY} {
		t.Run(encoding.String(), func(t *testing.T) {
			e := newExportEnv(t)
			files := make(captureExportFile, 1)
			e.svc.SetStorage(files)
			e.createSchema(e.schemaClient(), "orders", pubsubpb.Schema_PROTOCOL_BUFFER, definition)
			if err := e.topicWithSchema("typed", &pubsubpb.SchemaSettings{Schema: schemaName("orders"), Encoding: encoding}); err != nil {
				t.Fatal(err)
			}
			e.sub(&pubsubpb.Subscription{Name: subName("xsub"), Topic: topicName("typed"),
				CloudStorageConfig: &pubsubpb.CloudStorageConfig{Bucket: "bkt", MaxBytes: 1000,
					OutputFormat: &pubsubpb.CloudStorageConfig_AvroConfig_{AvroConfig: &pubsubpb.CloudStorageConfig_AvroConfig{
						UseTopicSchema: true, WriteMetadata: true,
					}},
				}})
			id := strings.Repeat("x", 1024)
			wire := []byte(fmt.Sprintf(`{"id":%q,"payload":"aGk=","counts":[2,3],"paid":true,"address":{"city":"Oslo"},"statusById":{"17":"open"},"serial":"18446744073709551615"}`, id))
			if encoding == pubsubpb.Encoding_BINARY {
				wire = protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), id)
				wire = protowire.AppendString(protowire.AppendTag(wire, 2, protowire.BytesType), "hi")
			}
			ids := e.publish("typed", &pubsub.Message{Data: wire, Attributes: map[string]string{"region": "eu"}})
			select {
			case body := <-files:
				rows := readAvro(t, body)
				if len(rows) != 1 {
					t.Fatalf("rows: %v", rows)
				}
				r := rows[0]
				if r["id"] != id || string(r["payload"].([]byte)) != "hi" || r["message_id"] != ids[0] || r["subscription_name"] != subName("xsub") || !e.clock.Now().Equal(r["publish_time"].(time.Time)) {
					t.Fatalf("row: %v", r)
				}
				if encoding == pubsubpb.Encoding_JSON && (fmt.Sprint(r["counts"]) != "[2 3]" || r["serial"] != "18446744073709551615" || fmt.Sprint(r["status_by_id"]) != "map[17:open]" || r["paid"] != true || fmt.Sprint(r["address"]) != "map[shop.Order.Address:map[city:Oslo]]") {
					t.Fatalf("converted fields: %v", r)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("no Avro file, export state is %s", e.gcsState())
			}
		})
	}
}

func TestExportServiceAccountPermission(t *testing.T) {
	for _, destination := range []string{"bigquery", "storage"} {
		t.Run(destination, func(t *testing.T) {
			e := newExportEnv(t)
			const email = "writer@my-project.iam.gserviceaccount.com"
			var sub *pubsubpb.Subscription
			var permission, resource string
			if destination == "bigquery" {
				e.bq.table("p.d.t", bigquery.Column{Name: "data", Type: "STRING"})
				sub = &pubsubpb.Subscription{BigqueryConfig: &pubsubpb.BigQueryConfig{Table: "p.d.t", ServiceAccountEmail: email}}
				permission, resource = "bigquery.tables.updateData", "projects/p/datasets/d/tables/t"
			} else {
				sub = gcs(&pubsubpb.CloudStorageConfig{Bucket: "bkt", ServiceAccountEmail: email, MaxBytes: 1000})
				permission, resource = "storage.objects.create", "projects/_/buckets/bkt"
			}
			var allowed atomic.Bool
			e.svc.SetExportAuthorizer(func(member, perm, res string) bool {
				return member == "serviceAccount:"+email && perm == permission && res == resource && allowed.Load()
			})
			if _, err := e.create(sub); err != nil {
				t.Fatal(err)
			}
			e.publish("tpc", &pubsub.Message{Data: []byte(strings.Repeat("x", 1000))})
			awaitExportState(t, e, "PERMISSION_DENIED")
			if e.backlog() != 1 || len(e.store.names()) != 0 || len(e.bq.tableRows("p.d.t")) != 0 {
				t.Fatal("permission denial lost or delivered the message")
			}
			allowed.Store(true)
			e.advance(10 * time.Second)
			awaitExportState(t, e, "ACTIVE")
			if e.backlog() != 0 {
				t.Fatal("successful retry did not acknowledge the message")
			}
		})
	}
}

func awaitExportState(t *testing.T, e *exportEnv, expected string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		e.svc.mu.Lock()
		sub := e.svc.subs[subName("xsub")]
		state := sub.GetBigqueryConfig().GetState().String()
		if sub.GetCloudStorageConfig() != nil {
			state = sub.GetCloudStorageConfig().GetState().String()
		}
		changed := e.svc.changed
		e.svc.mu.Unlock()
		if state == expected {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("export state: got %s, want %s", state, expected)
		}
	}
}
