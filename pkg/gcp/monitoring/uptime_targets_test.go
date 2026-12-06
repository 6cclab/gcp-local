package monitoring

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestUptimeGroupAndPrivateEndpoints(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	hits := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	const metric = "custom.googleapis.com/workers"
	for _, id := range []string{"one", "two"} {
		resource := &monitoredres.MonitoredResource{Type: "gce_instance", Labels: map[string]string{"project_id": project, "instance_id": id, "zone": "us-central1-a"}}
		if err := e.write(gauge(metric, nil, resource, e.clock.now(), 1)); err != nil {
			t.Fatal(err)
		}
	}
	group, err := e.groups.CreateGroup(e.ctx, &monitoringpb.CreateGroupRequest{Name: parent,
		Group: &monitoringpb.Group{DisplayName: "workers", Filter: "resource.type=\"gce_instance\""}})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.SetUptimeResolver(func(_ context.Context, _ string, resource *monitoredres.MonitoredResource, _ int32) []string {
		return []string{server.URL + "/" + resource.Labels["instance_id"]}
	})
	check := func(name string) *monitoringpb.UptimeCheckConfig {
		return &monitoringpb.UptimeCheckConfig{DisplayName: name, Timeout: durationpb.New(time.Second),
			CheckRequestType: &monitoringpb.UptimeCheckConfig_HttpCheck_{HttpCheck: &monitoringpb.UptimeCheckConfig_HttpCheck{Path: "/health"}},
		}
	}
	groupCheck := check("group")
	groupCheck.Resource = &monitoringpb.UptimeCheckConfig_ResourceGroup_{ResourceGroup: &monitoringpb.UptimeCheckConfig_ResourceGroup{
		GroupId: group.Name, ResourceType: monitoringpb.GroupResourceType_INSTANCE,
	}}
	if _, err := e.uptime.CreateUptimeCheckConfig(e.ctx, &monitoringpb.CreateUptimeCheckConfigRequest{Parent: parent, UptimeCheckConfig: groupCheck}); err != nil {
		t.Fatal(err)
	}
	privateCheck := check("private")
	privateCheck.CheckerType = monitoringpb.UptimeCheckConfig_VPC_CHECKERS
	privateCheck.Resource = &monitoringpb.UptimeCheckConfig_MonitoredResource{MonitoredResource: &monitoredres.MonitoredResource{
		Type: "servicedirectory_service", Labels: map[string]string{"project_id": project, "location": "us-central1",
			"namespace_name": "internal", "service_name": "checkout"},
	}}
	registry, err := json.Marshal(map[string][]string{
		parent + "/locations/us-central1/namespaces/internal/services/checkout": {server.URL + "/checkout"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.svc.stateDir, "service-directory.json"), registry, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.uptime.CreateUptimeCheckConfig(e.ctx, &monitoringpb.CreateUptimeCheckConfigRequest{Parent: parent, UptimeCheckConfig: privateCheck}); err != nil {
		t.Fatal(err)
	}
	e.svc.Tick()
	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{"/one/health", "/two/health", "/checkout/health"} {
		if hits[path] != 1 {
			t.Errorf("%s was checked %d times", path, hits[path])
		}
	}
	series := e.list("metric.type=\""+checkPassedType+"\"", e.clock.now(), e.clock.now(), nil)
	if len(series) != 3 {
		t.Fatalf("uptime series = %v", series)
	}
	for _, ts := range series {
		if !ts.Points[0].Value.GetBoolValue() {
			t.Errorf("failed check for %v", ts.Resource)
		}
	}
}

func TestSlackAndChatLocalWebhooks(t *testing.T) {
	e := newEnv(t)
	hook := newHook(t)
	var channels []string
	for _, channelType := range []string{"slack", "google_chat"} {
		channel, err := e.channels.CreateNotificationChannel(e.ctx, &monitoringpb.CreateNotificationChannelRequest{Name: parent,
			NotificationChannel: &monitoringpb.NotificationChannel{Type: channelType, Labels: map[string]string{"url": hook.srv.URL}}})
		if err != nil {
			t.Fatal(err)
		}
		channels = append(channels, channel.Name)
	}
	policy := e.queuePolicy(0, channels...)
	e.put(50)
	e.svc.Tick()
	items, err := e.svc.Outbox(project, policy.Name, 0)
	if err != nil || len(items) != 2 {
		t.Fatalf("outbox = %+v, %v", items, err)
	}
	hook.mu.Lock()
	defer hook.mu.Unlock()
	if len(hook.got) != 2 {
		t.Fatalf("webhooks = %v", hook.got)
	}
	for _, payload := range hook.got {
		if payload["text"] == "" || payload["text"] == nil {
			t.Errorf("webhook payload = %v", payload)
		}
	}
}
