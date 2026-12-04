package run

import (
	"regexp"
	"testing"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestValidateService(t *testing.T) {
	if err := validateService(webService("img")); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		edit func(*runpb.Service)
		code codes.Code
	}{
		"no template": {func(s *runpb.Service) { s.Template = nil }, codes.InvalidArgument},
		"no image":    {func(s *runpb.Service) { s.Template.Containers[0].Image = "" }, codes.InvalidArgument},
		"two ports": {func(s *runpb.Service) {
			s.Template.Containers[0].Ports = []*runpb.ContainerPort{{ContainerPort: 1}, {ContainerPort: 2}}
		}, codes.InvalidArgument},
		"bad env name": {func(s *runpb.Service) { s.Template.Containers[0].Env[0].Name = "1X" }, codes.InvalidArgument},
		"secret no ref": {func(s *runpb.Service) {
			s.Template.Containers[0].Env[0].Values = &runpb.EnvVar_ValueSource{ValueSource: &runpb.EnvVarSource{}}
		}, codes.InvalidArgument},
		"sidecar": {func(s *runpb.Service) {
			s.Template.Containers = append(s.Template.Containers, &runpb.Container{Image: "proxy"})
		}, codes.Unimplemented},
		"volume": {func(s *runpb.Service) { s.Template.Volumes = []*runpb.Volume{{Name: "v"}} }, codes.Unimplemented},
		"secret volume": {func(s *runpb.Service) {
			s.Template.Volumes = []*runpb.Volume{{Name: "v", VolumeType: &runpb.Volume_Secret{Secret: &runpb.SecretVolumeSource{Secret: "s"}}}}
		}, codes.Unimplemented},
		"bad connection name": {func(s *runpb.Service) {
			s.Template.Volumes = []*runpb.Volume{sqlVolume("cloudsql", "orders-db")}
		}, codes.InvalidArgument},
		"mount of no volume": {func(s *runpb.Service) {
			s.Template.Containers[0].VolumeMounts = []*runpb.VolumeMount{{Name: "nope", MountPath: "/cloudsql"}}
		}, codes.InvalidArgument},
		"relative mount path": {func(s *runpb.Service) {
			s.Template.Volumes = []*runpb.Volume{sqlVolume("cloudsql", "my-project:europe-west1:orders-db")}
			s.Template.Containers[0].VolumeMounts = []*runpb.VolumeMount{{Name: "cloudsql", MountPath: "cloudsql"}}
		}, codes.InvalidArgument},
		"two mount paths": {func(s *runpb.Service) {
			s.Template.Volumes = []*runpb.Volume{sqlVolume("a", "my-project:europe-west1:orders-db"), sqlVolume("b", "my-project:europe-west1:reports-db")}
			s.Template.Containers[0].VolumeMounts = []*runpb.VolumeMount{{Name: "a", MountPath: "/a"}, {Name: "b", MountPath: "/b"}}
		}, codes.Unimplemented},
		"split traffic": {func(s *runpb.Service) {
			s.Traffic = []*runpb.TrafficTarget{
				{Type: runpb.TrafficTargetAllocationType_TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST, Percent: 50},
				{Type: runpb.TrafficTargetAllocationType_TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION, Revision: "x", Percent: 50},
			}
		}, codes.Unimplemented},
		"latest below 100": {func(s *runpb.Service) {
			s.Traffic = []*runpb.TrafficTarget{{Type: runpb.TrafficTargetAllocationType_TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST, Percent: 50}}
		}, codes.Unimplemented},
		"source build": {func(s *runpb.Service) { s.BuildConfig = &runpb.BuildConfig{SourceLocation: "gs://b/src.zip"} }, codes.Unimplemented},
	}
	for name, c := range cases {
		s := webService("img")
		c.edit(s)
		if err := validateService(s); status.Code(err) != c.code {
			t.Errorf("%s: want %v, got %v", name, c.code, err)
		}
	}
	// Cloud SQL volumes are mounted, and one may be declared without a mount.
	s := webService("img")
	s.Template.Volumes = []*runpb.Volume{sqlVolume("cloudsql", "my-project:europe-west1:orders-db", "other-project:us-central1:reports"), sqlVolume("spare")}
	s.Template.Containers[0].VolumeMounts = []*runpb.VolumeMount{{Name: "cloudsql", MountPath: "/cloudsql"}}
	if err := validateService(s); err != nil {
		t.Errorf("Cloud SQL volume: %v", err)
	}
	// A tag on a revision with no traffic is fine.
	s = webService("img")
	s.Traffic = []*runpb.TrafficTarget{
		{Type: runpb.TrafficTargetAllocationType_TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST, Percent: 100},
		{Type: runpb.TrafficTargetAllocationType_TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION, Revision: "old", Tag: "canary"},
	}
	if err := validateService(s); err != nil {
		t.Errorf("tagged revision: %v", err)
	}
}

func TestParseServiceNameAndHost(t *testing.T) {
	if _, err := parseServiceName("projects/p-1/locations/europe-west1/services/Web"); status.Code(err) != codes.InvalidArgument {
		t.Errorf("uppercase ID: %v", err)
	}
	n, ok := parseHost("web.europe-west1.my-project.localhost:9006")
	if !ok || n != (serviceName{"my-project", "europe-west1", "web"}) {
		t.Errorf("host: %+v %v", n, ok)
	}
	for _, h := range []string{"localhost:9006", "web.localhost", "a.b.c.example.com", "web.nowhere.my-project.localhost"} {
		if _, ok := parseHost(h); ok {
			t.Errorf("%q read as a service host", h)
		}
	}
	if got := hostURL("http://localhost:9006", n); got != "http://web.europe-west1.my-project.localhost:9006" {
		t.Errorf("host URL: %s", got)
	}
}

func TestFillDefaults(t *testing.T) {
	s := webService("img")
	n := serviceName{"my-project", "europe-west1", "web"}
	fillDefaults(s, n, "http://localhost:9006", 1, time.Unix(0, 0))
	c := s.Template.Containers[0]
	if s.Uri != "http://localhost:9006/my-project/europe-west1/web" || !s.Reconciling || s.Ingress != runpb.IngressTraffic_INGRESS_TRAFFIC_ALL ||
		c.Ports[0].ContainerPort != 8080 || c.Resources.Limits["memory"] != "512Mi" || s.Template.Timeout.AsDuration() != 5*time.Minute ||
		len(s.Traffic) != 1 || s.Traffic[0].Percent != 100 || s.Uid == "" {
		t.Errorf("defaults: %v", s)
	}
	if containerPort(s) != "8080" {
		t.Errorf("port: %s", containerPort(s))
	}
	if id := revisionID(n, 12); !regexp.MustCompile(`^web-00012-[a-z]{3}$`).MatchString(id) {
		t.Errorf("revision ID: %s", id)
	}
}

func sqlVolume(name string, instances ...string) *runpb.Volume {
	return &runpb.Volume{Name: name, VolumeType: &runpb.Volume_CloudSqlInstance{CloudSqlInstance: &runpb.CloudSqlInstance{Instances: instances}}}
}
