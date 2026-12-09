package pubsub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/kms/apiv1/kmspb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"google.golang.org/api/idtoken"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/6cclab/stackyard/pkg/gcp/kms"
	"github.com/6cclab/stackyard/pkg/gcp/oidc"
)

func TestSubscriptionExpiryTracksActivityAcrossRestart(t *testing.T) {
	e := newEmulator(t)
	e.topic("tpc")
	for _, id := range []string{"idle", "active", "never"} {
		policy := &pubsubpb.ExpirationPolicy{}
		if id != "never" {
			policy.Ttl = durationpb.New(24 * time.Hour)
		}
		e.sub(&pubsubpb.Subscription{Name: subName(id), Topic: topicName("tpc"), ExpirationPolicy: policy, MessageRetentionDuration: durationpb.New(24 * time.Hour)})
	}
	e.advance(13 * time.Hour)
	e.pull("active", 1)
	e.stop()
	e = startEmulator(t, e.dir, e.clock)
	e.advance(11 * time.Hour)
	get := func(id string) error {
		_, err := e.client.SubscriptionAdminClient.GetSubscription(context.Background(), &pubsubpb.GetSubscriptionRequest{Subscription: subName(id)})
		return err
	}
	if err := get("idle"); status.Code(err) != codes.NotFound {
		t.Fatalf("idle subscription: %v", err)
	}
	if err := get("active"); err != nil {
		t.Fatalf("active subscription: %v", err)
	}
	e.advance(31 * 24 * time.Hour)
	if err := get("active"); status.Code(err) != codes.NotFound {
		t.Fatalf("formerly active subscription: %v", err)
	}
	if err := get("never"); err != nil {
		t.Fatalf("subscription with no TTL: %v", err)
	}
}

// Activity counts in the running service too, not only after a restart
// reloads it.
func TestSubscriptionActivityDefersExpiry(t *testing.T) {
	e := newEmulator(t)
	e.topic("tpc")
	e.sub(&pubsubpb.Subscription{Name: subName("busy"), Topic: topicName("tpc"),
		ExpirationPolicy: &pubsubpb.ExpirationPolicy{Ttl: durationpb.New(24 * time.Hour)}, MessageRetentionDuration: durationpb.New(24 * time.Hour)})
	e.advance(13 * time.Hour)
	e.pull("busy", 1)
	e.advance(13 * time.Hour)
	if _, err := e.client.SubscriptionAdminClient.GetSubscription(context.Background(), &pubsubpb.GetSubscriptionRequest{Subscription: subName("busy")}); err != nil {
		t.Fatalf("subscription pulled 13 hours ago: %v", err)
	}
}

type localCertsTransport struct{ endpoint *url.URL }

func (tr localCertsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = tr.endpoint.Scheme, tr.endpoint.Host
	return http.DefaultTransport.RoundTrip(req)
}

func TestPushOIDC(t *testing.T) {
	e := startEmulator(t, t.TempDir(), &stepClock{t: time.Now()})
	signer, err := oidc.Open(e.dir, e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	e.svc.SetIDTokens(signer)
	certs := httptest.NewServer(http.StripPrefix("/oauth2", signer.Handler(nil)))
	defer certs.Close()
	endpoint, err := url.Parse(certs.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	validator, err := idtoken.NewValidator(ctx, option.WithHTTPClient(&http.Client{Transport: localCertsTransport{endpoint}}))
	if err != nil {
		t.Fatal(err)
	}
	headers := make(chan string, 2)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case headers <- r.Header.Get("Authorization"):
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	const email = "push@my-project.iam.gserviceaccount.com"
	for _, tc := range []struct{ id, audience string }{{"default-aud", ""}, {"configured-aud", "https://orders.example"}} {
		e.topic(tc.id)
		e.sub(&pubsubpb.Subscription{Name: subName(tc.id), Topic: topicName(tc.id), PushConfig: &pubsubpb.PushConfig{
			PushEndpoint: target.URL, AuthenticationMethod: &pubsubpb.PushConfig_OidcToken_{OidcToken: &pubsubpb.PushConfig_OidcToken{
				ServiceAccountEmail: email, Audience: tc.audience,
			}},
		}})
		e.publish(tc.id, &pubsub.Message{Data: []byte("order")})
		want := tc.audience
		if want == "" {
			want = target.URL
		}
		select {
		case header := <-headers:
			token, ok := strings.CutPrefix(header, "Bearer ")
			if !ok {
				t.Fatalf("no bearer token on push: %q", header)
			}
			payload, err := validator.Validate(ctx, token, want)
			if err != nil || payload.Issuer != oidc.Issuer || payload.Claims["email"] != email {
				t.Fatalf("token claims: %v, error: %v", payload, err)
			}
		case <-ctx.Done():
			t.Fatal("push did not arrive")
		}
	}
}

func TestPublishWithDisabledTopicKey(t *testing.T) {
	ctx := context.Background()
	e := newEmulator(t)
	keys, err := kms.Open(e.dir, e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Close()
	e.svc.SetKeys(keys)
	create := func(name string) error {
		_, err := e.client.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topicName("tpc"), KmsKeyName: name})
		return err
	}
	parent := "projects/" + project + "/locations/us-central1"
	if err := create(parent + "/keyRings/events/cryptoKeys/orders"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("create with missing key: %v", err)
	}
	ring, err := keys.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: parent, KeyRingId: "events", KeyRing: &kmspb.KeyRing{}})
	if err != nil {
		t.Fatal(err)
	}
	key, err := keys.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring.Name, CryptoKeyId: "orders", CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}})
	if err != nil {
		t.Fatal(err)
	}
	if err := create(key.Name); err != nil {
		t.Fatal(err)
	}
	e.publish("tpc", &pubsub.Message{Data: []byte("before")})
	if _, err := keys.UpdateCryptoKeyVersion(ctx, &kmspb.UpdateCryptoKeyVersionRequest{
		CryptoKeyVersion: &kmspb.CryptoKeyVersion{Name: key.Primary.Name, State: kmspb.CryptoKeyVersion_DISABLED},
		UpdateMask:       &fieldmaskpb.FieldMask{Paths: []string{"state"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.publishRaw("tpc", &pubsubpb.PubsubMessage{Data: []byte("after")}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("publish with a disabled key: %v", err)
	}
}

func TestPublishStoragePolicyUsesEndpointHost(t *testing.T) {
	e := newEmulator(t)
	_, err := e.client.TopicAdminClient.CreateTopic(context.Background(), &pubsubpb.Topic{Name: topicName("tpc"),
		MessageStoragePolicy: &pubsubpb.MessageStoragePolicy{AllowedPersistenceRegions: []string{"us-central1"}, EnforceInTransit: true}})
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]int{
		"pubsub.us-central1.rep.googleapis.com":  http.StatusOK,
		"pubsub.europe-west1.rep.googleapis.com": http.StatusBadRequest,
		"localhost":                              http.StatusOK,
	} {
		req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/v1/"+topicName("tpc")+":publish", strings.NewReader(`{"messages":[{"data":"aGk="}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		res, err := e.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("publish on %s: got HTTP %d, want %d", host, res.StatusCode, want)
		}
	}
	conn, err := grpc.NewClient(e.srv.Listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithAuthority("pubsub.europe-west1.rep.googleapis.com"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = pubsubpb.NewPublisherClient(conn).Publish(ctx, &pubsubpb.PublishRequest{
		Topic: topicName("tpc"), Messages: []*pubsubpb.PubsubMessage{{Data: []byte("hi")}},
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("gRPC publish with a disallowed authority: %v", err)
	}

}
