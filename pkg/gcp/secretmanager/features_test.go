package secretmanager

// Regional secrets, notifications, rotation, expiry, delayed destruction,
// list filters and project numbers, through the client library with a
// stepped clock: time moves when a test says so.

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
)

const regionParent = "projects/my-project/locations/europe-west1"

func TestRegionalSecrets(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	for transport, c := range clients(t, e) {
		t.Run(transport, func(t *testing.T) {
			id := "regional-" + transport
			// A regional secret has no replication policy.
			if _, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: regionParent, SecretId: id, Secret: &secretmanagerpb.Secret{Replication: automatic()}}); code(err) != codes.InvalidArgument {
				t.Errorf("regional with replication: %v", err)
			}
			sec, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: regionParent, SecretId: id, Secret: &secretmanagerpb.Secret{Labels: map[string]string{"k": "v"}}})
			if err != nil {
				t.Fatal(err)
			}
			if want := regionParent + "/secrets/" + id; sec.Name != want || sec.Replication != nil {
				t.Fatalf("created %v, want name %s and no replication", sec, want)
			}
			v, err := c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec.Name, Payload: &secretmanagerpb.SecretPayload{Data: []byte("regional-value")}})
			if err != nil || v.Name != sec.Name+"/versions/1" || v.ReplicationStatus != nil {
				t.Fatalf("version: %v %v", v, err)
			}
			got, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: sec.Name + "/versions/latest"})
			if err != nil || string(got.Payload.Data) != "regional-value" {
				t.Errorf("access: %v %v", got, err)
			}
			// The same ID in the global namespace is another secret.
			if _, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: id, Secret: &secretmanagerpb.Secret{Replication: automatic()}}); err != nil {
				t.Errorf("global secret with the same ID: %v", err)
			}
			// Listing a location shows its secrets only.
			list := func(p string) (names []string) {
				it := c.ListSecrets(ctx, &secretmanagerpb.ListSecretsRequest{Parent: p})
				for {
					s, err := it.Next()
					if err == iterator.Done {
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					names = append(names, s.Name)
				}
			}
			if names := list(regionParent); len(names) < 1 || names[0] != sec.Name {
				t.Errorf("regional list: %v", names)
			}
			for _, n := range list(regionParent) {
				if n == parent+"/secrets/"+id {
					t.Errorf("global secret in the regional list")
				}
			}
			if _, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: "projects/my-project/locations/us-east1/secrets/" + id}); code(err) != codes.NotFound {
				t.Errorf("another location: %v", err)
			}
			if err := c.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{Name: sec.Name}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// pubsubFor wires a Pub/Sub service to the emulator and subscribes to a topic.
func pubsubFor(t *testing.T, e *emulator, topic string) func() []*pubsubpb.PubsubMessage {
	t.Helper()
	ctx := context.Background()
	ps, err := pubsub.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ps.Close() })
	ps.PullWait = 0
	if _, err := ps.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		t.Fatal(err)
	}
	sub := "projects/my-project/subscriptions/watch"
	if _, err := ps.CreateSubscription(ctx, &pubsubpb.Subscription{Name: sub, Topic: topic}); err != nil {
		t.Fatal(err)
	}
	e.svc.SetPublisher(ps)
	return func() []*pubsubpb.PubsubMessage {
		res, err := ps.Pull(ctx, &pubsubpb.PullRequest{Subscription: sub, MaxMessages: 100})
		if err != nil {
			t.Fatal(err)
		}
		var msgs []*pubsubpb.PubsubMessage
		var acks []string
		for _, m := range res.ReceivedMessages {
			msgs = append(msgs, m.Message)
			acks = append(acks, m.AckId)
		}
		if len(acks) > 0 {
			ps.Acknowledge(ctx, &pubsubpb.AcknowledgeRequest{Subscription: sub, AckIds: acks})
		}
		return msgs
	}
}

func eventTypes(msgs []*pubsubpb.PubsubMessage) (out []string) {
	for _, m := range msgs {
		out = append(out, m.Attributes["eventType"])
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRotationAndNotifications(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	e.svc.SetProjectNumbers(true)
	topic := "projects/my-project/topics/secret-events"
	pull := pubsubFor(t, e, topic)
	c := e.grpcClient
	number := gcplocal.ProjectNumber("my-project")

	first := e.clock.Now().Add(2 * time.Hour)
	sec, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: "rotating", Secret: &secretmanagerpb.Secret{
		Replication: automatic(), Topics: []*secretmanagerpb.Topic{{Name: topic}},
		Rotation: &secretmanagerpb.Rotation{NextRotationTime: timestamppb.New(first), RotationPeriod: durationpb.New(24 * time.Hour)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec.Name, Payload: &secretmanagerpb.SecretPayload{Data: []byte("x")}})
	c.DisableSecretVersion(ctx, &secretmanagerpb.DisableSecretVersionRequest{Name: v.Name})
	c.EnableSecretVersion(ctx, &secretmanagerpb.EnableSecretVersionRequest{Name: v.Name})
	c.DestroySecretVersion(ctx, &secretmanagerpb.DestroySecretVersionRequest{Name: v.Name})
	c.UpdateSecret(ctx, &secretmanagerpb.UpdateSecretRequest{Secret: &secretmanagerpb.Secret{Name: sec.Name, Labels: map[string]string{"a": "b"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}}})

	msgs := pull()
	want := []string{"SECRET_CREATE", "SECRET_VERSION_ADD", "SECRET_VERSION_DISABLE", "SECRET_VERSION_ENABLE", "SECRET_VERSION_DESTROY", "SECRET_UPDATE"}
	if got := eventTypes(msgs); !equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	// Google's attributes, with the project number in names.
	m := msgs[1]
	if m.Attributes["secretId"] != "projects/"+number+"/secrets/rotating" || m.Attributes["versionId"] != "projects/"+number+"/secrets/rotating/versions/1" ||
		m.Attributes["dataFormat"] != "JSON_API_V1" || m.Attributes["timestamp"] == "" {
		t.Errorf("attributes %v", m.Attributes)
	}
	if len(msgs[0].Data) == 0 || len(msgs[5].Data) == 0 {
		t.Error("no data in a notification")
	}

	// Before the time, nothing is sent.
	e.advance(time.Hour)
	e.svc.Tick()
	if got := pull(); len(got) != 0 {
		t.Fatalf("early: %v", eventTypes(got))
	}
	// At the time: one message, and the next time is a period later.
	e.advance(time.Hour + time.Minute)
	e.svc.Tick()
	got := pull()
	if !equal(eventTypes(got), []string{"SECRET_ROTATE"}) {
		t.Fatalf("at the time: %v", eventTypes(got))
	}
	cur, _ := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: sec.Name})
	if want := first.Add(24 * time.Hour); !cur.Rotation.NextRotationTime.AsTime().Equal(want) {
		t.Errorf("next rotation %v, want %v", cur.Rotation.NextRotationTime.AsTime(), want)
	}
	// A second Tick at the same time sends nothing more.
	e.svc.Tick()
	if got := pull(); len(got) != 0 {
		t.Errorf("repeat tick: %v", eventTypes(got))
	}
	e.advance(24 * time.Hour)
	e.svc.Tick()
	if got := pull(); !equal(eventTypes(got), []string{"SECRET_ROTATE"}) {
		t.Errorf("next period: %v", eventTypes(got))
	}

	// Rotation needs a topic and a period of an hour or more.
	if _, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: "no-topic", Secret: &secretmanagerpb.Secret{
		Replication: automatic(), Rotation: &secretmanagerpb.Rotation{NextRotationTime: timestamppb.New(first)}}}); code(err) != codes.InvalidArgument {
		t.Errorf("rotation without a topic: %v", err)
	}
}

func TestExpiry(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	topic := "projects/my-project/topics/expiry"
	pull := pubsubFor(t, e, topic)
	c := e.grpcClient
	mk := func(id string, ttl time.Duration) *secretmanagerpb.Secret {
		s, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: id, Secret: &secretmanagerpb.Secret{
			Replication: automatic(), Topics: []*secretmanagerpb.Topic{{Name: topic}}, Expiration: &secretmanagerpb.Secret_Ttl{Ttl: durationpb.New(ttl)}}})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ticked, lazy := mk("expires-ticked", time.Hour), mk("expires-lazy", 2*time.Hour)
	forever := mk("no-expiry", time.Hour)
	c.UpdateSecret(ctx, &secretmanagerpb.UpdateSecretRequest{Secret: &secretmanagerpb.Secret{Name: forever.Name}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"expire_time"}}})
	pull() // the creates

	e.advance(59 * time.Minute)
	e.svc.Tick()
	if _, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: ticked.Name}); err != nil {
		t.Fatalf("before expiry: %v", err)
	}
	e.advance(2 * time.Minute)
	e.svc.Tick()
	if _, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: ticked.Name}); code(err) != codes.NotFound {
		t.Errorf("after expiry: %v", err)
	}
	msgs := pull()
	if len(msgs) != 1 || msgs[0].Attributes["eventType"] != "SECRET_DELETE" || msgs[0].Attributes["deleteType"] != "EXPIRATION" {
		t.Errorf("expiry notification: %v", msgs)
	}
	// Without a tick, the next call finds it gone too.
	e.advance(time.Hour)
	if _, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: lazy.Name}); code(err) != codes.NotFound {
		t.Errorf("expired between ticks: %v", err)
	}
	if _, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: forever.Name}); err != nil {
		t.Errorf("a secret whose expiry was cleared: %v", err)
	}
}

func TestDelayedDestroy(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	c := e.grpcClient
	sec, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: "delayed", Secret: &secretmanagerpb.Secret{
		Replication: automatic(), VersionDestroyTtl: durationpb.New(48 * time.Hour)}})
	if err != nil {
		t.Fatal(err)
	}
	add := func(s string) *secretmanagerpb.SecretVersion {
		v, err := c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec.Name, Payload: &secretmanagerpb.SecretPayload{Data: []byte(s)}})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	one, two := add("one"), add("two")

	// Destroy schedules: the version is disabled, with the time it goes.
	due := e.clock.Now().Add(48 * time.Hour)
	v, err := c.DestroySecretVersion(ctx, &secretmanagerpb.DestroySecretVersionRequest{Name: one.Name})
	if err != nil || v.State != secretmanagerpb.SecretVersion_DISABLED || !v.ScheduledDestroyTime.AsTime().Equal(due) {
		t.Fatalf("destroy: %v %v", v, err)
	}
	if _, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: one.Name}); code(err) != codes.FailedPrecondition {
		t.Errorf("access while scheduled: %v", err)
	}
	// Enabling it first cancels the destruction.
	e.advance(24 * time.Hour)
	v, err = c.EnableSecretVersion(ctx, &secretmanagerpb.EnableSecretVersionRequest{Name: one.Name})
	if err != nil || v.State != secretmanagerpb.SecretVersion_ENABLED || v.ScheduledDestroyTime != nil {
		t.Fatalf("enable: %v %v", v, err)
	}
	e.advance(48 * time.Hour)
	e.svc.Tick()
	if got, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: one.Name}); err != nil || string(got.Payload.Data) != "one" {
		t.Errorf("a re-enabled version after its old time: %v %v", got, err)
	}

	// Left alone, it's destroyed at its time, and not before.
	if _, err := c.DestroySecretVersion(ctx, &secretmanagerpb.DestroySecretVersionRequest{Name: two.Name}); err != nil {
		t.Fatal(err)
	}
	e.advance(47 * time.Hour)
	e.svc.Tick()
	if v, _ := c.GetSecretVersion(ctx, &secretmanagerpb.GetSecretVersionRequest{Name: two.Name}); v.State != secretmanagerpb.SecretVersion_DISABLED {
		t.Errorf("an hour early: %v", v.State)
	}
	e.advance(2 * time.Hour)
	e.svc.Tick()
	v, _ = c.GetSecretVersion(ctx, &secretmanagerpb.GetSecretVersionRequest{Name: two.Name})
	if v.State != secretmanagerpb.SecretVersion_DESTROYED || v.DestroyTime == nil {
		t.Fatalf("at its time: %v", v)
	}
	if _, err := c.EnableSecretVersion(ctx, &secretmanagerpb.EnableSecretVersionRequest{Name: two.Name}); code(err) != codes.FailedPrecondition {
		t.Errorf("enable a destroyed version: %v", err)
	}
}

func TestListFilters(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	for transport, c := range clients(t, e) {
		t.Run(transport, func(t *testing.T) {
			for id, env := range map[string]string{"api-" + transport: "prod", "web-" + transport: "dev", "job-" + transport: "prod"} {
				if _, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: id, Secret: &secretmanagerpb.Secret{
					Replication: automatic(), Labels: map[string]string{"env": env}}}); err != nil {
					t.Fatal(err)
				}
			}
			list := func(filter string) (ids []string, err error) {
				it := c.ListSecrets(ctx, &secretmanagerpb.ListSecretsRequest{Parent: parent, Filter: filter})
				for {
					s, err := it.Next()
					if err == iterator.Done {
						return ids, nil
					}
					if err != nil {
						return nil, err
					}
					ids = append(ids, s.Name[len(parent+"/secrets/"):])
				}
			}
			got, err := list("labels.env=prod name:" + transport)
			if err != nil || !equal(got, []string{"api-" + transport, "job-" + transport}) {
				t.Errorf("prod: %v %v", got, err)
			}
			got, err = list("(labels.env=dev OR name:api-" + transport + ") name:" + transport)
			if err != nil || !equal(got, []string{"api-" + transport, "web-" + transport}) {
				t.Errorf("or: %v %v", got, err)
			}
			got, err = list("NOT labels.env:prod name:" + transport)
			if err != nil || !equal(got, []string{"web-" + transport}) {
				t.Errorf("not: %v %v", got, err)
			}
			if _, err := list("nope=1"); code(err) != codes.InvalidArgument {
				t.Errorf("a bad filter: %v", err)
			}

			sec := parent + "/secrets/api-" + transport
			for _, s := range []string{"a", "b", "c"} {
				c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: sec, Payload: &secretmanagerpb.SecretPayload{Data: []byte(s)}})
			}
			c.DisableSecretVersion(ctx, &secretmanagerpb.DisableSecretVersionRequest{Name: sec + "/versions/2"})
			c.DestroySecretVersion(ctx, &secretmanagerpb.DestroySecretVersionRequest{Name: sec + "/versions/1"})
			var states []string
			it := c.ListSecretVersions(ctx, &secretmanagerpb.ListSecretVersionsRequest{Parent: sec, Filter: "state:(ENABLED OR DISABLED)"})
			for {
				v, err := it.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				states = append(states, v.State.String())
			}
			if !equal(states, []string{"ENABLED", "DISABLED"}) {
				t.Errorf("version filter: %v", states)
			}
		})
	}
}

func TestProjectNumbers(t *testing.T) {
	ctx := context.Background()
	e := startEmulator(t, t.TempDir())
	e.svc.SetProjectNumbers(true)
	number := gcplocal.ProjectNumber("my-project")
	for transport, c := range clients(t, e) {
		t.Run(transport, func(t *testing.T) {
			id := "numbered-" + transport
			sec, err := c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: parent, SecretId: id, Secret: &secretmanagerpb.Secret{Replication: automatic()}})
			if err != nil {
				t.Fatal(err)
			}
			byNumber := "projects/" + number + "/secrets/" + id
			if sec.Name != byNumber {
				t.Fatalf("created name %s, want %s", sec.Name, byNumber)
			}
			// The ID and the number name the same secret.
			for _, name := range []string{parent + "/secrets/" + id, byNumber} {
				v, err := c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: name, Payload: &secretmanagerpb.SecretPayload{Data: []byte("v")}})
				if err != nil || v.Name[:len("projects/"+number)] != "projects/"+number {
					t.Errorf("add by %s: %v %v", name, v, err)
				}
			}
			got, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: byNumber + "/versions/2"})
			if err != nil || got.Name != byNumber+"/versions/2" {
				t.Errorf("access by number: %v %v", got, err)
			}
			it := c.ListSecrets(ctx, &secretmanagerpb.ListSecretsRequest{Parent: "projects/" + number})
			found := false
			for {
				s, err := it.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				found = found || s.Name == byNumber
			}
			if !found {
				t.Error("list by number didn't return the secret under its number")
			}
			if _, err := c.GetSecret(ctx, &secretmanagerpb.GetSecretRequest{Name: "projects/999999999999/secrets/" + id}); code(err) != codes.NotFound {
				t.Errorf("an unknown number: %v", err)
			}
		})
	}
}
