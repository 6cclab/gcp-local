package run

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/genproto/googleapis/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"local-stack/pkg/containers"
	"local-stack/pkg/localstack"
)

var (
	serviceIDPattern = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,47}[a-z0-9])?$`)
	locationPattern  = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
	envNamePattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
)

// serviceName is projects/{project}/locations/{location}/services/{id}.
type serviceName struct{ Project, Location, ID string }

func (n serviceName) String() string {
	return "projects/" + n.Project + "/locations/" + n.Location + "/services/" + n.ID
}

func (n serviceName) parent() string {
	return "projects/" + n.Project + "/locations/" + n.Location
}

func parseParent(parent string) (project, location string, err error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/REGION.", parent)
	}
	if localstack.ValidateProjectID(p[1]) != nil {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid project ID in %q.", parent)
	}
	if !locationPattern.MatchString(p[3]) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid region %q: use a region such as europe-west1.", p[3])
	}
	return p[1], p[3], nil
}

func parseServiceName(name string) (serviceName, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != "services" {
		return serviceName{}, status.Errorf(codes.InvalidArgument, "Invalid service name %q: use projects/PROJECT_ID/locations/REGION/services/SERVICE_ID.", name)
	}
	project, location, err := parseParent(strings.Join(p[:4], "/"))
	if err != nil {
		return serviceName{}, err
	}
	if !serviceIDPattern.MatchString(p[5]) {
		return serviceName{}, status.Errorf(codes.InvalidArgument, "Invalid service ID %q: use up to 49 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen.", p[5])
	}
	return serviceName{project, location, p[5]}, nil
}

// validateService checks what local-stack can run: one container from an
// image, configured with environment variables, a port, and a command.
// connectionName is a Cloud SQL instance's PROJECT:REGION:INSTANCE.
var connectionName = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]:[a-z]+-[a-z]+[0-9]+:[a-z][a-z0-9-]*$`)

// checkVolumes accepts Cloud SQL volumes, the one kind local-stack mounts:
// each Cloud SQL instance's socket, at the path the container mounts it.
func checkVolumes(vols []*runpb.Volume, mounts []*runpb.VolumeMount) error {
	cloudSQL := map[string]bool{}
	for _, v := range vols {
		sql := v.GetCloudSqlInstance()
		if sql == nil {
			return status.Errorf(codes.Unimplemented, "local-stack mounts Cloud SQL volumes only; volume %q is another kind.", v.Name)
		}
		for _, inst := range sql.Instances {
			if !connectionName.MatchString(inst) {
				return status.Errorf(codes.InvalidArgument, "Invalid Cloud SQL instance %q in volume %q: use PROJECT:REGION:INSTANCE.", inst, v.Name)
			}
		}
		cloudSQL[v.Name] = true
	}
	for i, m := range mounts {
		if !cloudSQL[m.Name] {
			return status.Errorf(codes.InvalidArgument, "Volume mount %q doesn't match any volume in the template.", m.Name)
		}
		if !strings.HasPrefix(m.MountPath, "/") {
			return status.Errorf(codes.InvalidArgument, "Volume mount %q needs an absolute mount_path.", m.Name)
		}
		if i > 0 {
			return status.Error(codes.Unimplemented, "local-stack mounts Cloud SQL sockets at one path per container.")
		}
	}
	return nil
}

// cloudSQLMounts are the container mounts for a template's Cloud SQL
// volumes: the socket volume, at the path the container mounts it.
func cloudSQLMounts(stateKey string, mounts []*runpb.VolumeMount) map[string]string {
	if len(mounts) == 0 {
		return nil
	}
	return map[string]string{containers.CloudSQLVolume(stateKey): mounts[0].MountPath}
}

func validateService(s *runpb.Service) error {
	if s.GetBuildConfig() != nil && s.GetBuildConfig().GetSourceLocation() != "" {
		return status.Error(codes.Unimplemented, "local-stack doesn't build Cloud Run services from source. Build the image and deploy that.")
	}
	t := s.GetTemplate()
	if t == nil || len(t.Containers) == 0 {
		return status.Error(codes.InvalidArgument, "The service needs a template with a container.")
	}
	if len(t.Containers) > 1 {
		return status.Error(codes.Unimplemented, "local-stack runs one container per service; sidecars aren't emulated.")
	}
	if err := checkVolumes(t.Volumes, t.Containers[0].VolumeMounts); err != nil {
		return err
	}
	c := t.Containers[0]
	if c.Image == "" {
		return status.Error(codes.InvalidArgument, "The container needs an image.")
	}
	if len(c.Ports) > 1 {
		return status.Error(codes.InvalidArgument, "A container can expose one port.")
	}
	for _, p := range c.Ports {
		if p.ContainerPort < 0 || p.ContainerPort > 65535 {
			return status.Errorf(codes.InvalidArgument, "Invalid container port %d.", p.ContainerPort)
		}
	}
	for _, e := range c.Env {
		if !envNamePattern.MatchString(e.Name) {
			return status.Errorf(codes.InvalidArgument, "Invalid environment variable name %q.", e.Name)
		}
		if src := e.GetValueSource(); src != nil && src.GetSecretKeyRef().GetSecret() == "" {
			return status.Errorf(codes.InvalidArgument, "Environment variable %s needs value_source.secret_key_ref.secret.", e.Name)
		}
	}
	for _, tt := range s.Traffic {
		latest := tt.Type == runpb.TrafficTargetAllocationType_TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST
		if !latest && tt.Percent > 0 {
			return status.Error(codes.Unimplemented, "local-stack sends all traffic to the latest revision; splitting traffic between revisions isn't emulated.")
		}
		if latest && tt.Percent != 100 && tt.Percent != 0 {
			return status.Error(codes.Unimplemented, "local-stack sends all traffic to the latest revision; splitting traffic between revisions isn't emulated.")
		}
	}
	return nil
}

// containerPort is the port the service's container listens on.
func containerPort(s *runpb.Service) string {
	for _, p := range s.GetTemplate().GetContainers()[0].GetPorts() {
		if p.ContainerPort > 0 {
			return strconv.Itoa(int(p.ContainerPort))
		}
	}
	return containers.DefaultPort
}

// serviceURL is where local-stack serves a Cloud Run service.
func serviceURL(baseURL string, n serviceName) string {
	return strings.TrimSuffix(baseURL, "/") + "/" + n.Project + "/" + n.Location + "/" + n.ID
}

// hostURL serves the service at the root of a *.localhost name, for apps
// that need to own the whole path.
func hostURL(baseURL string, n serviceName) string {
	host := strings.TrimPrefix(strings.TrimSuffix(baseURL, "/"), "http://")
	_, port, _ := strings.Cut(host, ":")
	if port != "" {
		port = ":" + port
	}
	return "http://" + n.ID + "." + n.Location + "." + n.Project + ".localhost" + port
}

// parseHost reads the service from a *.localhost Host header
// (SERVICE.REGION.PROJECT.localhost[:port]).
func parseHost(host string) (serviceName, bool) {
	host, _, _ = strings.Cut(host, ":")
	p := strings.Split(host, ".")
	if len(p) != 4 || p[3] != "localhost" {
		return serviceName{}, false
	}
	n, err := parseServiceName("projects/" + p[2] + "/locations/" + p[1] + "/services/" + p[0])
	return n, err == nil
}

func computeServiceAccount(project string) string {
	return localstack.ProjectNumber(project) + "-compute@developer.gserviceaccount.com"
}

// fillDefaults sets the fields Cloud Run fills in on a new generation of a
// service: defaults for what the request left out, and outputs. The service
// is reconciling until its revision is ready.
func fillDefaults(s *runpb.Service, n serviceName, baseURL string, generation int64, now time.Time) {
	ts := timestamppb.New(now)
	s.Name = n.String()
	s.Generation = generation
	if s.Uid == "" {
		s.Uid = randomUUID()
	}
	if s.CreateTime == nil {
		s.CreateTime = ts
		s.Creator = "local-stack"
	}
	s.UpdateTime = ts
	s.LastModifier = "local-stack"
	if s.Ingress == runpb.IngressTraffic_INGRESS_TRAFFIC_UNSPECIFIED {
		s.Ingress = runpb.IngressTraffic_INGRESS_TRAFFIC_ALL
	}
	if s.LaunchStage == api.LaunchStage_LAUNCH_STAGE_UNSPECIFIED {
		s.LaunchStage = api.LaunchStage_GA
	}
	t := s.Template
	if t.Timeout == nil {
		t.Timeout = durationpb.New(5 * time.Minute)
	}
	if t.ServiceAccount == "" {
		t.ServiceAccount = computeServiceAccount(n.Project)
	}
	if t.MaxInstanceRequestConcurrency == 0 {
		t.MaxInstanceRequestConcurrency = 80
	}
	if t.Scaling == nil {
		t.Scaling = &runpb.RevisionScaling{}
	}
	if t.Scaling.MaxInstanceCount == 0 {
		t.Scaling.MaxInstanceCount = 100
	}
	c := t.Containers[0]
	if c.Resources == nil {
		c.Resources = &runpb.ResourceRequirements{CpuIdle: true}
	}
	if len(c.Resources.Limits) == 0 {
		c.Resources.Limits = map[string]string{"cpu": "1000m", "memory": "512Mi"}
	}
	if len(c.Ports) == 0 {
		c.Ports = []*runpb.ContainerPort{{Name: "http1", ContainerPort: 8080}}
	}
	if len(s.Traffic) == 0 {
		s.Traffic = []*runpb.TrafficTarget{{Type: runpb.TrafficTargetAllocationType_TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST, Percent: 100}}
	}
	s.Uri = serviceURL(baseURL, n)
	s.Urls = []string{s.Uri, hostURL(baseURL, n)}
	s.Reconciling = true
	s.TerminalCondition = &runpb.Condition{Type: "Ready", State: runpb.Condition_CONDITION_PENDING, LastTransitionTime: ts}
	s.Etag = `"` + strconv.FormatInt(now.UnixNano(), 36) + `"`
}

// markReady records a deployed revision (its full name): the service serves it.
func markReady(s *runpb.Service, revision string, now time.Time) {
	ts := timestamppb.New(now)
	s.Reconciling = false
	s.ObservedGeneration = s.Generation
	s.LatestCreatedRevision = revision
	s.LatestReadyRevision = s.LatestCreatedRevision
	s.TerminalCondition = &runpb.Condition{Type: "Ready", State: runpb.Condition_CONDITION_SUCCEEDED, LastTransitionTime: ts}
	s.Conditions = []*runpb.Condition{
		{Type: "RoutesReady", State: runpb.Condition_CONDITION_SUCCEEDED, LastTransitionTime: ts},
		{Type: "ConfigurationsReady", State: runpb.Condition_CONDITION_SUCCEEDED, LastTransitionTime: ts},
	}
	s.TrafficStatuses = nil
	for _, t := range s.Traffic {
		s.TrafficStatuses = append(s.TrafficStatuses, &runpb.TrafficTargetStatus{Type: t.Type, Revision: t.Revision, Percent: t.Percent, Tag: t.Tag})
	}
}

// markFailed records a deploy that failed.
func markFailed(s *runpb.Service, message string, now time.Time) {
	s.Reconciling = false
	s.ObservedGeneration = s.Generation
	s.TerminalCondition = &runpb.Condition{Type: "Ready", State: runpb.Condition_CONDITION_FAILED, Message: message, LastTransitionTime: timestamppb.New(now)}
}

// revisionID names a service's revision for a generation: hello-00002-xyz.
func revisionID(n serviceName, generation int64) string {
	b := make([]byte, 2)
	rand.Read(b)
	letters := "abcdefghijklmnopqrstuvwxyz"
	suffix := string([]byte{letters[int(b[0])%26], letters[int(b[1])%26], letters[(int(b[0])+int(b[1]))%26]})
	return fmt.Sprintf("%s-%05d-%s", n.ID, generation, suffix)
}

// revisionOf is the Revision resource for a service's template.
func revisionOf(s *runpb.Service, id string, now time.Time) *runpb.Revision {
	t := s.Template
	ts := timestamppb.New(now)
	return &runpb.Revision{
		Name: s.Name + "/revisions/" + id, Uid: randomUUID(), Generation: 1,
		Labels: t.Labels, Annotations: t.Annotations, CreateTime: ts, UpdateTime: ts,
		LaunchStage: s.LaunchStage, Service: s.Name, Scaling: t.Scaling,
		MaxInstanceRequestConcurrency: t.MaxInstanceRequestConcurrency, Timeout: t.Timeout,
		ServiceAccount: t.ServiceAccount, Containers: t.Containers, ExecutionEnvironment: t.ExecutionEnvironment,
		ObservedGeneration: 1,
		Conditions:         []*runpb.Condition{{Type: "Ready", State: runpb.Condition_CONDITION_SUCCEEDED, LastTransitionTime: ts}},
	}
}

func randomUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
