package run

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/containers"
)

func TestPickRevision(t *testing.T) {
	targets := []*runpb.TrafficTargetStatus{
		{Revision: "one", Percent: 50}, {Revision: "two", Percent: 50}, {Revision: "three", Tag: "preview"},
	}
	for _, tt := range []struct {
		tag  string
		draw int
		want string
	}{
		{"", 0, "one"}, {"", 49, "one"}, {"", 50, "two"}, {"", 99, "two"},
		{"preview", 75, "three"}, {"missing", 24, ""},
	} {
		if got := pickRevision(targets, tt.tag, tt.draw); got != tt.want {
			t.Errorf("pickRevision(%q, %d) = %q, want %q", tt.tag, tt.draw, got, tt.want)
		}
	}
}

func TestTrafficAndRevisionDeletion(t *testing.T) {
	ctx := context.Background()
	var draw atomic.Int32
	e := newEnvWith(t, func(o *Options) { o.Random = func() int { return int(draw.Load()) } })
	s := e.create("web", webService("one"))
	old := s.LatestReadyRevision
	s.Template.Containers[0].Image = "two"
	s.Traffic = []*runpb.TrafficTarget{
		{Type: byRevision, Revision: shortRevision(old), Percent: 50, Tag: "preview"},
		{Type: latest, Percent: 50},
	}
	s = e.update(s)
	if s.TrafficStatuses[0].GetUri() == "" || s.TrafficStatuses[1].Revision != shortRevision(s.LatestReadyRevision) {
		t.Fatalf("traffic statuses: %v", s.TrafficStatuses)
	}
	for _, tc := range []struct {
		draw              int
		host, path, image string
	}{
		{49, "", "/my-project/europe-west1/web", "one"},
		{50, "", "/my-project/europe-west1/web", "two"},
		{99, "", "/my-project/europe-west1/preview---web/test", "one"},
		{99, "preview---web.europe-west1.my-project.localhost", "/test", "one"},
	} {
		draw.Store(int32(tc.draw))
		if code, echo := e.call("GET", tc.host, tc.path); code != 200 || echo.Image != tc.image {
			t.Errorf("request returned %d %+v, want %q", code, echo, tc.image)
		}
	}
	if _, err := e.svc.DeleteRevision(ctx, &runpb.DeleteRevisionRequest{Name: old}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("delete serving revision: %v", err)
	}
	s.Traffic = []*runpb.TrafficTarget{{Type: latest, Percent: 100}}
	e.update(s)
	if _, err := e.svc.DeleteRevision(ctx, &runpb.DeleteRevisionRequest{Name: old}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetRevision(ctx, &runpb.GetRevisionRequest{Name: old}); status.Code(err) != codes.NotFound {
		t.Fatalf("deleted revision: %v", err)
	}
}

func TestScalingAdmissionAndIdle(t *testing.T) {
	var ticks atomic.Int64
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	e := newEnvWith(t, func(o *Options) { o.Now = func() time.Time { return now.Add(time.Duration(ticks.Load())) } })
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	e.rt.Handler = func(containers.Container) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			<-release
			w.WriteHeader(http.StatusOK)
		})
	}
	svc := webService("scale")
	svc.Template.Scaling = &runpb.RevisionScaling{MinInstanceCount: 1, MaxInstanceCount: 2}
	svc.Template.MaxInstanceRequestConcurrency = 1
	s := e.create("web", svc)
	if got := len(e.rt.Running()); got != 1 {
		t.Fatalf("warm instances: %d", got)
	}
	done := make(chan int, 3)
	for range 3 {
		go func() {
			res, err := http.Get(s.Uri)
			if err != nil {
				done <- 0
				return
			}
			res.Body.Close()
			done <- res.StatusCode
		}()
	}
	<-entered
	<-entered
	if delay := <-e.timers.added; delay != 10*time.Second {
		t.Errorf("queue delay: %v", delay)
	}
	e.timers.fire()
	if code := <-done; code != http.StatusTooManyRequests {
		t.Errorf("queued request: %d", code)
	}
	close(release)
	for range 2 {
		if code := <-done; code != http.StatusOK {
			t.Errorf("admitted request: %d", code)
		}
	}
	ticks.Store(int64(16 * time.Minute))
	e.svc.Tick(context.Background())
	if got := len(e.rt.Running()); got != 1 {
		t.Errorf("instances after idle timeout: %d", got)
	}
}

func TestStartupProbeFailure(t *testing.T) {
	e := newEnv(t)
	s := webService("probe")
	s.Template.Containers[0].StartupProbe = &runpb.Probe{
		FailureThreshold: 2, PeriodSeconds: 1, ProbeType: &runpb.Probe_HttpGet{HttpGet: &runpb.HTTPGetAction{Path: "/fail"}},
	}
	op, err := e.svc.CreateService(context.Background(), &runpb.CreateServiceRequest{Parent: parent, ServiceId: "web", Service: s})
	if err != nil {
		t.Fatal(err)
	}
	if delay := <-e.timers.added; delay != time.Second {
		t.Errorf("startup period: %v", delay)
	}
	e.timers.fire()
	if err := e.wait(op.Name).GetError(); err == nil || !strings.Contains(err.Message, "failed its startup probe") {
		t.Fatalf("deploy error: %v", err)
	}
	got, _ := e.svc.GetService(context.Background(), &runpb.GetServiceRequest{Name: parent + "/services/web"})
	rev, err := e.svc.GetRevision(context.Background(), &runpb.GetRevisionRequest{Name: got.LatestCreatedRevision})
	if err != nil || got.LatestReadyRevision != "" || rev.Conditions[0].State != runpb.Condition_CONDITION_FAILED {
		t.Fatalf("service %v, revision %v, error %v", got, rev, err)
	}
}

func TestIngressSources(t *testing.T) {
	e := newEnv(t)
	svc := webService("private")
	svc.Ingress = runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_ONLY
	got := e.create("web", svc)
	for _, tc := range []struct {
		name   string
		client *http.Client
		url    string
		want   int
	}{
		{"external", e.srv.Client(), got.Uri, 404},
		{"local delivery", e.svc.InternalClient(e.srv.Client()), got.Uri, 200},
		{"managed container", e.srv.Client(), ContainerEndpoint(e.srv.URL, e.svc.internalKey) + "/my-project/europe-west1/web", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.client.Get(tc.url)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != tc.want {
				t.Errorf("status %d, want %d", res.StatusCode, tc.want)
			}
		})
	}
	tryLB := func(want int) {
		req := httptest.NewRequest(http.MethodGet, got.Uri, nil)
		res := httptest.NewRecorder()
		LoadBalancer(e.srv.Config.Handler).ServeHTTP(res, req)
		if res.Code != want {
			t.Errorf("load balancer: %d, want %d", res.Code, want)
		}
	}
	tryLB(404)
	got.Ingress = runpb.IngressTraffic_INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER
	got = e.update(got)
	tryLB(200)
}

func TestLivenessReplacement(t *testing.T) {
	e := newEnv(t)
	started := make(chan string, 2)
	e.rt.Mu.Lock()
	e.rt.StartErr = func(c containers.Container) error {
		started <- c.Name
		return nil
	}
	e.rt.Mu.Unlock()
	svc := webService("probe")
	svc.Template.Scaling = &runpb.RevisionScaling{MinInstanceCount: 1}
	svc.Template.Containers[0].LivenessProbe = &runpb.Probe{
		PeriodSeconds: 2, FailureThreshold: 1, ProbeType: &runpb.Probe_HttpGet{HttpGet: &runpb.HTTPGetAction{Path: "/fail"}},
	}
	e.create("live", svc)
	first := <-started
	if delay := <-e.timers.added; delay != 2*time.Second {
		t.Errorf("liveness period: %v", delay)
	}
	e.timers.fire()
	select {
	case next := <-started:
		if next == first {
			t.Errorf("restarted instance reused the name %q", first)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("liveness probe did not replace the instance")
	}
}
