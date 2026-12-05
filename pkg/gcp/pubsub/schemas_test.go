package pubsub

// The Schema service and topics with schema settings, through the Go client's
// generated Schema client and Publisher.

import (
	"context"
	"strings"
	"testing"
	"time"

	vkit "cloud.google.com/go/pubsub/v2/apiv1"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func schemaName(id string) string { return "projects/" + project + "/schemas/" + id }

const avroV1 = `{"type":"record","name":"Order","fields":[{"name":"id","type":"string"}]}`
const avroV2 = `{"type":"record","name":"Order","fields":[{"name":"id","type":"string"},{"name":"qty","type":"int"}]}`

func (e *emulator) schemaClient() *vkit.SchemaClient {
	e.t.Helper()
	c, err := vkit.NewSchemaClient(context.Background()) // reads PUBSUB_EMULATOR_HOST
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return c
}

func (e *emulator) createSchema(c *vkit.SchemaClient, id string, typ pubsubpb.Schema_Type, def string) *pubsubpb.Schema {
	e.t.Helper()
	sc, err := c.CreateSchema(context.Background(), &pubsubpb.CreateSchemaRequest{
		Parent: "projects/" + project, SchemaId: id, Schema: &pubsubpb.Schema{Type: typ, Definition: def}})
	if err != nil {
		e.t.Fatalf("create schema %s: %v", id, err)
	}
	return sc
}

func (e *emulator) topicWithSchema(id string, ss *pubsubpb.SchemaSettings) error {
	_, err := e.client.TopicAdminClient.CreateTopic(context.Background(), &pubsubpb.Topic{Name: topicName(id), SchemaSettings: ss})
	return err
}

func (e *emulator) publishRaw(topic string, msgs ...*pubsubpb.PubsubMessage) error {
	_, err := e.client.TopicAdminClient.Publish(context.Background(), &pubsubpb.PublishRequest{Topic: topicName(topic), Messages: msgs})
	return err
}

func TestSchemaLifecycle(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	c := e.schemaClient()

	v1 := e.createSchema(c, "orders", pubsubpb.Schema_AVRO, avroV1)
	if v1.Name != schemaName("orders") || v1.RevisionId == "" || v1.RevisionCreateTime == nil || v1.Definition != avroV1 {
		t.Fatalf("created %v", v1)
	}
	if _, err := c.CreateSchema(ctx, &pubsubpb.CreateSchemaRequest{Parent: "projects/" + project, SchemaId: "orders", Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_AVRO, Definition: avroV1}}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := c.CreateSchema(ctx, &pubsubpb.CreateSchemaRequest{Parent: "projects/" + project, SchemaId: "broken", Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_AVRO, Definition: "{"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad definition: %v", err)
	}
	if _, err := c.GetSchema(ctx, &pubsubpb.GetSchemaRequest{Name: schemaName("missing")}); status.Code(err) != codes.NotFound {
		t.Errorf("missing: %v", err)
	}

	// Revisions: commit adds one, a get by name@revision finds the old one.
	v2, err := c.CommitSchema(ctx, &pubsubpb.CommitSchemaRequest{Name: schemaName("orders"), Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_AVRO, Definition: avroV2}})
	if err != nil || v2.RevisionId == v1.RevisionId || v2.Definition != avroV2 {
		t.Fatalf("commit: %v %v", v2, err)
	}
	if _, err := c.CommitSchema(ctx, &pubsubpb.CommitSchemaRequest{Name: schemaName("orders"), Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_PROTOCOL_BUFFER, Definition: `syntax = "proto3"; message M {}`}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("commit of another type: %v", err)
	}
	latest, _ := c.GetSchema(ctx, &pubsubpb.GetSchemaRequest{Name: schemaName("orders")})
	if latest.RevisionId != v2.RevisionId {
		t.Errorf("get returns revision %s, want the latest %s", latest.RevisionId, v2.RevisionId)
	}
	old, err := c.GetSchema(ctx, &pubsubpb.GetSchemaRequest{Name: schemaName("orders") + "@" + v1.RevisionId})
	if err != nil || old.Definition != avroV1 {
		t.Errorf("get by revision: %v %v", old, err)
	}
	basic, _ := c.GetSchema(ctx, &pubsubpb.GetSchemaRequest{Name: schemaName("orders"), View: pubsubpb.SchemaView_BASIC})
	if basic.Definition != "" || basic.Type != pubsubpb.Schema_AVRO {
		t.Errorf("BASIC view: %v", basic)
	}

	// Revisions list newest first, and page.
	var ids []string
	it := c.ListSchemaRevisions(ctx, &pubsubpb.ListSchemaRevisionsRequest{Name: schemaName("orders"), PageSize: 1, View: pubsubpb.SchemaView_FULL})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.RevisionId)
	}
	if strings.Join(ids, ",") != v2.RevisionId+","+v1.RevisionId {
		t.Errorf("revisions %v, want [%s %s]", ids, v2.RevisionId, v1.RevisionId)
	}

	// Rollback makes a new revision from an old one.
	v3, err := c.RollbackSchema(ctx, &pubsubpb.RollbackSchemaRequest{Name: schemaName("orders"), RevisionId: v1.RevisionId})
	if err != nil || v3.Definition != avroV1 || v3.RevisionId == v1.RevisionId {
		t.Fatalf("rollback: %v %v", v3, err)
	}
	if _, err := c.RollbackSchema(ctx, &pubsubpb.RollbackSchemaRequest{Name: schemaName("orders"), RevisionId: "nope"}); status.Code(err) != codes.NotFound {
		t.Errorf("rollback to a missing revision: %v", err)
	}

	// Deleting revisions, down to the last, which can't go.
	after, err := c.DeleteSchemaRevision(ctx, &pubsubpb.DeleteSchemaRevisionRequest{Name: schemaName("orders"), RevisionId: v3.RevisionId})
	if err != nil || after.RevisionId != v2.RevisionId {
		t.Fatalf("delete revision: %v %v", after, err)
	}
	if _, err := c.DeleteSchemaRevision(ctx, &pubsubpb.DeleteSchemaRevisionRequest{Name: schemaName("orders") + "@" + v2.RevisionId}); err != nil {
		t.Fatalf("delete revision by name@revision: %v", err)
	}
	if _, err := c.DeleteSchemaRevision(ctx, &pubsubpb.DeleteSchemaRevisionRequest{Name: schemaName("orders"), RevisionId: v1.RevisionId}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deleting the only revision: %v", err)
	}

	// List, and delete.
	e.createSchema(c, "events", pubsubpb.Schema_PROTOCOL_BUFFER, protoOrder)
	var names []string
	lit := c.ListSchemas(ctx, &pubsubpb.ListSchemasRequest{Parent: "projects/" + project})
	for {
		s, err := lit.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if s.Definition != "" {
			t.Errorf("list shows the definition by default: %v", s)
		}
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != schemaName("events")+","+schemaName("orders") {
		t.Errorf("schemas %v", names)
	}
	if err := c.DeleteSchema(ctx, &pubsubpb.DeleteSchemaRequest{Name: schemaName("events")}); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteSchema(ctx, &pubsubpb.DeleteSchemaRequest{Name: schemaName("events")}); status.Code(err) != codes.NotFound {
		t.Errorf("second delete: %v", err)
	}
}

func TestValidateSchemaAndMessage(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	c := e.schemaClient()
	parent := "projects/" + project
	if _, err := c.ValidateSchema(ctx, &pubsubpb.ValidateSchemaRequest{Parent: parent, Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_AVRO, Definition: avroV1}}); err != nil {
		t.Errorf("valid schema: %v", err)
	}
	if _, err := c.ValidateSchema(ctx, &pubsubpb.ValidateSchemaRequest{Parent: parent, Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_AVRO, Definition: `{"type":"nope"}`}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("invalid schema: %v", err)
	}

	e.createSchema(c, "orders", pubsubpb.Schema_AVRO, avroV1)
	byName := func(msg string) error {
		_, err := c.ValidateMessage(ctx, &pubsubpb.ValidateMessageRequest{Parent: parent,
			SchemaSpec: &pubsubpb.ValidateMessageRequest_Name{Name: schemaName("orders")}, Message: []byte(msg), Encoding: pubsubpb.Encoding_JSON})
		return err
	}
	if err := byName(`{"id":"1"}`); err != nil {
		t.Errorf("valid message: %v", err)
	}
	if err := byName(`{"id":1}`); status.Code(err) != codes.InvalidArgument {
		t.Errorf("invalid message: %v", err)
	}
	_, err := c.ValidateMessage(ctx, &pubsubpb.ValidateMessageRequest{Parent: parent,
		SchemaSpec: &pubsubpb.ValidateMessageRequest_Schema{Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_PROTOCOL_BUFFER, Definition: protoOrder}},
		Message:    []byte(`{"id":"x","qty":1}`), Encoding: pubsubpb.Encoding_JSON})
	if err != nil {
		t.Errorf("inline schema: %v", err)
	}
	if _, err := c.ValidateMessage(ctx, &pubsubpb.ValidateMessageRequest{Parent: parent,
		SchemaSpec: &pubsubpb.ValidateMessageRequest_Name{Name: schemaName("missing")}, Message: []byte(`{}`), Encoding: pubsubpb.Encoding_JSON}); status.Code(err) != codes.NotFound {
		t.Errorf("missing schema: %v", err)
	}
}

func TestTopicSchemaValidatesPublishes(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	c := e.schemaClient()
	v1 := e.createSchema(c, "orders", pubsubpb.Schema_AVRO, avroV1)
	if err := e.topicWithSchema("orders-topic", &pubsubpb.SchemaSettings{Schema: schemaName("orders"), Encoding: pubsubpb.Encoding_JSON}); err != nil {
		t.Fatal(err)
	}
	e.sub(&pubsubpb.Subscription{Name: subName("orders-sub"), Topic: topicName("orders-topic")})

	// An invalid message is refused with Google's wording, and not stored.
	err := e.publishRaw("orders-topic", &pubsubpb.PubsubMessage{Data: []byte(`{"id":1}`)})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "Invalid data in message: Message failed schema validation") {
		t.Fatalf("invalid publish: %v", err)
	}
	// One bad message refuses the whole request.
	err = e.publishRaw("orders-topic", &pubsubpb.PubsubMessage{Data: []byte(`{"id":"ok"}`)}, &pubsubpb.PubsubMessage{Data: []byte(`nope`)})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("mixed publish: %v", err)
	}
	if got := e.pull("orders-sub", 10); len(got) != 0 {
		t.Fatalf("refused messages were stored: %v", data(got))
	}

	// A valid one is delivered with the schema attributes Pub/Sub adds.
	if err := e.publishRaw("orders-topic", &pubsubpb.PubsubMessage{Data: []byte(`{"id":"1"}`), Attributes: map[string]string{"k": "v"}}); err != nil {
		t.Fatal(err)
	}
	got := e.pull("orders-sub", 10)
	if len(got) != 1 {
		t.Fatalf("pull: %v", data(got))
	}
	want := map[string]string{
		"k":                           "v",
		"googclient_schemaname":       schemaName("orders"),
		"googclient_schemaencoding":   "JSON",
		"googclient_schemarevisionid": v1.RevisionId,
	}
	for k, v := range want {
		if got[0].Message.Attributes[k] != v {
			t.Errorf("attribute %s = %q, want %q (all: %v)", k, got[0].Message.Attributes[k], v, got[0].Message.Attributes)
		}
	}

	// Clients can't set the goog attributes themselves.
	if err := e.publishRaw("orders-topic", &pubsubpb.PubsubMessage{Data: []byte(`{"id":"1"}`), Attributes: map[string]string{"googclient_schemaname": "x"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("client-set schema attribute: %v", err)
	}

	// Topic settings are checked when the topic is made.
	for name, ss := range map[string]*pubsubpb.SchemaSettings{
		"missing schema":   {Schema: schemaName("nope"), Encoding: pubsubpb.Encoding_JSON},
		"no encoding":      {Schema: schemaName("orders")},
		"missing revision": {Schema: schemaName("orders"), Encoding: pubsubpb.Encoding_JSON, FirstRevisionId: "nope"},
	} {
		if err := e.topicWithSchema("bad-"+strings.ReplaceAll(name, " ", "-"), ss); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}

	// Deleting the schema marks the topic; publishes then aren't validated.
	if err := c.DeleteSchema(ctx, &pubsubpb.DeleteSchemaRequest{Name: schemaName("orders")}); err != nil {
		t.Fatal(err)
	}
	topic, _ := e.client.TopicAdminClient.GetTopic(ctx, &pubsubpb.GetTopicRequest{Topic: topicName("orders-topic")})
	if topic.SchemaSettings.Schema != "_deleted-schema_" {
		t.Errorf("topic schema after delete: %v", topic.SchemaSettings)
	}
	if err := e.publishRaw("orders-topic", &pubsubpb.PubsubMessage{Data: []byte(`anything`)}); err != nil {
		t.Errorf("publish with a deleted schema: %v", err)
	}
}

func TestTopicSchemaBinaryAndProto(t *testing.T) {
	e := newEmulator(t)
	c := e.schemaClient()
	e.createSchema(c, "avro-bin", pubsubpb.Schema_AVRO, avroV1)
	e.createSchema(c, "proto-orders", pubsubpb.Schema_PROTOCOL_BUFFER, protoOrder)
	for topic, ss := range map[string]*pubsubpb.SchemaSettings{
		"avro-binary":  {Schema: schemaName("avro-bin"), Encoding: pubsubpb.Encoding_BINARY},
		"proto-json":   {Schema: schemaName("proto-orders"), Encoding: pubsubpb.Encoding_JSON},
		"proto-binary": {Schema: schemaName("proto-orders"), Encoding: pubsubpb.Encoding_BINARY},
	} {
		if err := e.topicWithSchema(topic, ss); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		topic string
		data  []byte
		ok    bool
	}{
		{"avro-binary", []byte{0x02, 'a'}, true},
		{"avro-binary", []byte(`{"id":"a"}`), false},
		{"proto-json", []byte(`{"id":"a","qty":2}`), true},
		{"proto-json", []byte(`{"id":"a","qty":"x"}`), false},
		{"proto-binary", []byte{0x0a, 0x01, 'a', 0x10, 0x02}, true},
		{"proto-binary", []byte{0x0a, 0x09, 'a'}, false},
	} {
		err := e.publishRaw(tc.topic, &pubsubpb.PubsubMessage{Data: tc.data})
		if (err == nil) != tc.ok {
			t.Errorf("%s %q: ok=%v, err=%v", tc.topic, tc.data, tc.ok, err)
		}
	}
}

// first_revision_id and last_revision_id bound the revisions a topic accepts;
// the newest allowed revision that validates is the one reported.
func TestTopicSchemaRevisionRange(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	c := e.schemaClient()
	v1 := e.createSchema(c, "orders", pubsubpb.Schema_AVRO, avroV1)
	v2, err := c.CommitSchema(ctx, &pubsubpb.CommitSchemaRequest{Name: schemaName("orders"), Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_AVRO, Definition: avroV2}})
	if err != nil {
		t.Fatal(err)
	}
	enc := pubsubpb.Encoding_JSON
	for topic, ss := range map[string]*pubsubpb.SchemaSettings{
		"any-rev": {Schema: schemaName("orders"), Encoding: enc},
		"only-v1": {Schema: schemaName("orders"), Encoding: enc, LastRevisionId: v1.RevisionId},
		"only-v2": {Schema: schemaName("orders"), Encoding: enc, FirstRevisionId: v2.RevisionId},
	} {
		if err := e.topicWithSchema(topic, ss); err != nil {
			t.Fatal(err)
		}
		e.sub(&pubsubpb.Subscription{Name: subName(topic + "-sub"), Topic: topicName(topic)})
	}
	if err := e.topicWithSchema("backwards", &pubsubpb.SchemaSettings{Schema: schemaName("orders"), Encoding: enc, FirstRevisionId: v2.RevisionId, LastRevisionId: v1.RevisionId}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("first newer than last: %v", err)
	}

	onlyV1, onlyV2 := `{"id":"a"}`, `{"id":"a","qty":1}`
	// avroV1 messages with extra fields still validate against v1 (unknown
	// fields are skipped), so v2-shaped data is the discriminating v1 case only
	// for "only-v2", which needs qty.
	for _, tc := range []struct {
		topic, msg, wantRev string // wantRev "" means refused
	}{
		{"any-rev", onlyV2, v2.RevisionId},
		{"any-rev", onlyV1, v1.RevisionId},
		{"only-v1", onlyV2, v1.RevisionId},
		{"only-v2", onlyV1, ""},
		{"only-v2", onlyV2, v2.RevisionId},
	} {
		err := e.publishRaw(tc.topic, &pubsubpb.PubsubMessage{Data: []byte(tc.msg)})
		if tc.wantRev == "" {
			if status.Code(err) != codes.InvalidArgument {
				t.Errorf("%s %s: want refused, got %v", tc.topic, tc.msg, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s %s: %v", tc.topic, tc.msg, err)
			continue
		}
		got := e.pull(tc.topic+"-sub", 1)
		if len(got) != 1 || got[0].Message.Attributes["googclient_schemarevisionid"] != tc.wantRev {
			t.Errorf("%s %s: revision attribute %v, want %s", tc.topic, tc.msg, got, tc.wantRev)
			continue
		}
		e.ack(tc.topic+"-sub", got...)
	}
}

func TestSchemasSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	clock := &stepClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	e := startEmulator(t, dir, clock)
	c := e.schemaClient()
	v1 := e.createSchema(c, "orders", pubsubpb.Schema_AVRO, avroV1)
	v2, _ := c.CommitSchema(context.Background(), &pubsubpb.CommitSchemaRequest{Name: schemaName("orders"), Schema: &pubsubpb.Schema{Type: pubsubpb.Schema_AVRO, Definition: avroV2}})
	if err := e.topicWithSchema("orders-topic", &pubsubpb.SchemaSettings{Schema: schemaName("orders"), Encoding: pubsubpb.Encoding_JSON}); err != nil {
		t.Fatal(err)
	}
	e.stop()

	e = startEmulator(t, dir, clock)
	c = e.schemaClient()
	var revs []string
	it := c.ListSchemaRevisions(context.Background(), &pubsubpb.ListSchemaRevisionsRequest{Name: schemaName("orders")})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		revs = append(revs, r.RevisionId)
	}
	if strings.Join(revs, ",") != v2.RevisionId+","+v1.RevisionId {
		t.Errorf("revisions after restart: %v", revs)
	}
	if err := e.publishRaw("orders-topic", &pubsubpb.PubsubMessage{Data: []byte(`{"id":1}`)}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("validation after restart: %v", err)
	}
}
