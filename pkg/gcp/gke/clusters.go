package gke

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var (
	resourceName = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,38}[a-z0-9])?$`)
	locationName = regexp.MustCompile(`^[a-z]+(?:-[a-z][a-z0-9]*)*[0-9](?:-[a-z])?$`)
)

type address struct {
	project, location, cluster, pool string
}

func (a address) key() string { return a.location + "/" + a.cluster }

func legacy(name, project, zone, cluster, pool string) string {
	if name != "" {
		return name
	}
	name = "projects/" + project + "/locations/" + zone
	if cluster != "" {
		name += "/clusters/" + cluster
	}
	if pool != "" {
		name += "/nodePools/" + pool
	}
	return name
}

func (s *Service) parse(name string, depth int) (address, error) {
	p := strings.Split(name, "/")
	if len(p) != depth || p[0] != "projects" || (p[2] != "locations" && p[2] != "zones") {
		return address{}, status.Errorf(codes.InvalidArgument, "Invalid resource name %q.", name)
	}
	project, ok := gcplocal.ResolveProject(s.dir, p[1])
	if !ok || (!locationName.MatchString(p[3]) && !(depth == 4 && p[3] == "-")) {
		return address{}, status.Errorf(codes.InvalidArgument, "Invalid project or location in %q.", name)
	}
	a := address{project: project, location: p[3]}
	if depth >= 6 {
		if p[4] != "clusters" || !resourceName.MatchString(p[5]) {
			return address{}, status.Errorf(codes.InvalidArgument, "Invalid cluster name in %q.", name)
		}
		a.cluster = p[5]
	}
	if depth == 8 {
		if p[6] != "nodePools" || !resourceName.MatchString(p[7]) {
			return address{}, status.Errorf(codes.InvalidArgument, "Invalid node pool name in %q.", name)
		}
		a.pool = p[7]
	}
	return a, nil
}

func clusterAt(p *projectState, a address) (*clusterState, error) {
	if p != nil && p.Clusters[a.key()] != nil {
		return p.Clusters[a.key()], nil
	}
	return nil, status.Errorf(codes.NotFound, "Not found: projects/%s/locations/%s/clusters/%s.", a.project, a.location, a.cluster)
}

func validateCluster(c *pb.Cluster) error {
	if !resourceName.MatchString(c.GetName()) {
		return status.Error(codes.InvalidArgument, "Cluster name must be 1-40 characters long, begin with a lowercase letter, and contain only lowercase letters, digits, or hyphens. It must end with a letter or digit.")
	}
	if c.InitialNodeCount < 0 {
		return status.Error(codes.InvalidArgument, "initialNodeCount must be non-negative.")
	}
	if c.InitialNodeCount != 0 && len(c.NodePools) != 0 {
		return status.Error(codes.InvalidArgument, "initialNodeCount and nodePools are mutually exclusive.")
	}
	if c.GetAutopilot().GetEnabled() {
		if c.InitialNodeCount != 0 || len(c.NodePools) != 0 || c.NodeConfig != nil {
			return status.Error(codes.InvalidArgument, "Autopilot clusters do not support specifying node pools or node configuration.")
		}
	} else if c.InitialNodeCount == 0 && len(c.NodePools) == 0 {
		return status.Error(codes.InvalidArgument, "At least one node pool must be specified.")
	}
	return nil
}

func resolveVersion(version, fallback string) (string, error) {
	switch version {
	case "", "-", "latest", "1.34":
		return fallback, nil
	case Version, previousVersion:
		return version, nil
	default:
		return "", status.Errorf(codes.InvalidArgument, "Unsupported Kubernetes version %q.", version)
	}
}

func (s *Service) CreateCluster(_ context.Context, r *pb.CreateClusterRequest) (*pb.Operation, error) {
	a, err := s.parse(legacy(r.Parent, r.ProjectId, r.Zone, "", ""), 4)
	if err != nil {
		return nil, err
	}
	if a.location == "-" {
		return nil, status.Error(codes.InvalidArgument, "A zone or region is required.")
	}
	if err := validateCluster(r.Cluster); err != nil {
		return nil, err
	}
	c := proto.CloneOf(r.Cluster)
	a.cluster = c.Name
	version, err := resolveVersion(c.InitialClusterVersion, Version)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.copyProject(a.project)
	if p.Clusters[a.key()] != nil {
		return nil, status.Errorf(codes.AlreadyExists, "Already exists: %s.", a.cluster)
	}
	c.Id = shortHash(fmt.Sprintf("%s/%s/%d", a.project, a.key(), p.Serial+1))
	c.Location, c.Zone = a.location, a.location
	c.SelfLink = apiRoot + legacy("", a.project, a.location, a.cluster, "")
	c.CurrentMasterVersion, c.CurrentNodeVersion, c.InitialClusterVersion = version, version, version
	c.CreateTime = timestamp(s.now())
	c.Endpoint = ""
	if c.MasterAuth == nil {
		c.MasterAuth = &pb.MasterAuth{}
	}
	c.MasterAuth.ClusterCaCertificate = ""
	if len(c.Locations) == 0 {
		c.Locations = []string{a.location}
	}
	if c.Network == "" {
		c.Network = "default"
	}
	if c.Subnetwork == "" {
		c.Subnetwork = "default"
	}
	if c.ReleaseChannel == nil {
		c.ReleaseChannel = &pb.ReleaseChannel{Channel: pb.ReleaseChannel_REGULAR}
	}
	if c.NetworkConfig == nil {
		c.NetworkConfig = &pb.NetworkConfig{}
	}
	if c.NetworkConfig.Network == "" {
		c.NetworkConfig.Network = c.Network
	}
	if c.NetworkConfig.Subnetwork == "" {
		c.NetworkConfig.Subnetwork = c.Subnetwork
	}
	c.LabelFingerprint = shortHash(c.Id)
	if c.InitialNodeCount > 0 {
		c.NodePools = []*pb.NodePool{{Name: "default-pool", InitialNodeCount: c.InitialNodeCount, Config: c.NodeConfig}}
	}
	names := map[string]bool{}
	for _, pool := range c.NodePools {
		if names[pool.GetName()] {
			return nil, status.Errorf(codes.InvalidArgument, "Duplicate node pool %q.", pool.GetName())
		}
		if err := initPool(c, pool); err != nil {
			return nil, err
		}
		pool.InstanceGroupUrls = groupURLs(a.project, c, pool)
		names[pool.Name] = true
	}
	return s.start(a.project, p, a.key(), &clusterState{Spec: c}, pb.Operation_CREATE_CLUSTER, "", pb.Cluster_PROVISIONING)
}

func (s *Service) GetCluster(_ context.Context, r *pb.GetClusterRequest) (*pb.Cluster, error) {
	a, err := s.parse(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, ""), 6)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := clusterAt(s.projects[a.project], a)
	if err != nil {
		return nil, err
	}
	return clusterView(c), nil
}

func (s *Service) ListClusters(_ context.Context, r *pb.ListClustersRequest) (*pb.ListClustersResponse, error) {
	a, err := s.parse(legacy(r.Parent, r.ProjectId, r.Zone, "", ""), 4)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	response := &pb.ListClustersResponse{}
	if p := s.projects[a.project]; p != nil {
		for _, c := range p.Clusters {
			if a.location == "-" || a.location == c.Spec.Location {
				response.Clusters = append(response.Clusters, clusterView(c))
			}
		}
	}
	sort.Slice(response.Clusters, func(i, j int) bool { return response.Clusters[i].SelfLink < response.Clusters[j].SelfLink })
	return response, nil
}

func clusterView(c *clusterState) *pb.Cluster {
	out := proto.CloneOf(c.Spec)
	if c.RemovingPool != nil {
		out.NodePools = append(out.NodePools, proto.CloneOf(c.RemovingPool))
	}
	return out
}

type change func(*clusterState) error

func (s *Service) mutate(a address, kind pb.Operation_Type, target string, state pb.Cluster_Status, apply change) (*pb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.copyProject(a.project)
	c, err := clusterAt(p, a)
	if err != nil {
		return nil, err
	}
	if c.Spec.Status != pb.Cluster_RUNNING && c.Spec.Status != pb.Cluster_ERROR {
		return nil, status.Errorf(codes.FailedPrecondition, "Cluster %s is currently %s.", a.cluster, c.Spec.Status)
	}
	next := *c
	next.Spec, next.Previous = proto.CloneOf(c.Spec), c.Spec
	if err := apply(&next); err != nil {
		return nil, err
	}
	return s.start(a.project, p, a.key(), &next, kind, target, state)
}

func (s *Service) changeCluster(name string, kind pb.Operation_Type, apply change) (*pb.Operation, error) {
	a, err := s.parse(name, 6)
	if err != nil {
		return nil, err
	}
	return s.mutate(a, kind, "", pb.Cluster_RECONCILING, apply)
}

func (s *Service) DeleteCluster(_ context.Context, r *pb.DeleteClusterRequest) (*pb.Operation, error) {
	a, err := s.parse(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, ""), 6)
	if err != nil {
		return nil, err
	}
	return s.mutate(a, pb.Operation_DELETE_CLUSTER, "", pb.Cluster_STOPPING, func(*clusterState) error { return nil })
}

func (s *Service) UpdateCluster(_ context.Context, r *pb.UpdateClusterRequest) (*pb.Operation, error) {
	if r.Update == nil {
		return nil, status.Error(codes.InvalidArgument, "Cluster update is required.")
	}
	return s.changeCluster(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, ""), pb.Operation_UPDATE_CLUSTER, func(c *clusterState) error {
		update := proto.CloneOf(r.Update)
		if update.DesiredMasterVersion != "" {
			version, err := resolveVersion(update.DesiredMasterVersion, Version)
			if err != nil {
				return err
			}
			c.Spec.CurrentMasterVersion = version
		}
		if update.DesiredNodeVersion != "" {
			version, err := resolveVersion(update.DesiredNodeVersion, c.Spec.CurrentMasterVersion)
			if err != nil {
				return err
			}
			for _, pool := range c.Spec.NodePools {
				if update.DesiredNodePoolId == "" || update.DesiredNodePoolId == pool.Name {
					pool.Version = version
					pool.Status = pb.NodePool_RECONCILING
				}
			}
		}
		// Most update fields use the matching Cluster field with a desired_ prefix.
		if c.Spec.NetworkConfig == nil {
			c.Spec.NetworkConfig = &pb.NetworkConfig{}
		}
		dst := c.Spec.ProtoReflect()
		update.ProtoReflect().Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
			name := strings.TrimPrefix(string(field.Name()), "desired_")
			if name == "etag" {
				return true
			}
			if !setUpdateField(dst, name, field, value) {
				setUpdateField(c.Spec.NetworkConfig.ProtoReflect(), name, field, value)
			}
			return true
		})
		if c.Updates == nil {
			c.Updates = update
		} else {
			c.Updates = proto.CloneOf(c.Updates)
			proto.Merge(c.Updates, update)
		}
		return nil
	})
}

func setUpdateField(dst protoreflect.Message, name string, src protoreflect.FieldDescriptor, value protoreflect.Value) bool {
	field := dst.Descriptor().Fields().ByName(protoreflect.Name(name))
	if field == nil || field.Kind() != src.Kind() || field.IsList() != src.IsList() || field.IsMap() != src.IsMap() ||
		(field.Kind() == protoreflect.MessageKind && field.Message().FullName() != src.Message().FullName()) ||
		(field.Kind() == protoreflect.EnumKind && field.Enum().FullName() != src.Enum().FullName()) {
		return false
	}
	dst.Set(field, value)
	return true
}

func (s *Service) SetLabels(_ context.Context, r *pb.SetLabelsRequest) (*pb.Operation, error) {
	return s.changeCluster(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, ""), pb.Operation_UPDATE_CLUSTER, func(c *clusterState) error {
		if r.LabelFingerprint != c.Spec.LabelFingerprint {
			return status.Error(codes.FailedPrecondition, "Label fingerprint does not match.")
		}
		c.Spec.ResourceLabels = proto.CloneOf(r).ResourceLabels
		c.Spec.LabelFingerprint = shortHash(c.Spec.LabelFingerprint)
		return nil
	})
}

func (s *Service) SetMaintenancePolicy(_ context.Context, r *pb.SetMaintenancePolicyRequest) (*pb.Operation, error) {
	return s.changeCluster(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, ""), pb.Operation_UPDATE_CLUSTER, func(c *clusterState) error {
		c.Spec.MaintenancePolicy = proto.CloneOf(r).MaintenancePolicy
		if c.Spec.MaintenancePolicy != nil {
			c.Spec.MaintenancePolicy.ResourceVersion = shortHash(c.Spec.Id + timestamp(s.now()))
		}
		return nil
	})
}

func (s *Service) SetMasterAuth(_ context.Context, r *pb.SetMasterAuthRequest) (*pb.Operation, error) {
	return s.changeCluster(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, ""), pb.Operation_UPDATE_CLUSTER, func(c *clusterState) error {
		if r.Update != nil {
			update := proto.CloneOf(r.Update)
			update.ClusterCaCertificate = c.Spec.GetMasterAuth().GetClusterCaCertificate()
			c.Spec.MasterAuth = update
		}
		return nil
	})
}

func (s *Service) SetLegacyAbac(_ context.Context, r *pb.SetLegacyAbacRequest) (*pb.Operation, error) {
	return s.changeCluster(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, ""), pb.Operation_UPDATE_CLUSTER, func(c *clusterState) error {
		c.Spec.LegacyAbac = &pb.LegacyAbac{Enabled: r.Enabled}
		return nil
	})
}

func (s *Service) StartIPRotation(_ context.Context, r *pb.StartIPRotationRequest) (*pb.Operation, error) {
	return s.changeCluster(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, ""), pb.Operation_UPDATE_CLUSTER, func(c *clusterState) error {
		c.RotatingIP, c.RotateCredentials = true, r.RotateCredentials
		return nil
	})
}

func (s *Service) CompleteIPRotation(_ context.Context, r *pb.CompleteIPRotationRequest) (*pb.Operation, error) {
	return s.changeCluster(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, ""), pb.Operation_UPDATE_CLUSTER, func(c *clusterState) error {
		if !c.RotatingIP {
			return status.Error(codes.FailedPrecondition, "IP rotation is not in progress.")
		}
		c.RotatingIP, c.RotateCredentials = false, false
		return nil
	})
}

func (s *Service) GetServerConfig(_ context.Context, r *pb.GetServerConfigRequest) (*pb.ServerConfig, error) {
	a, err := s.parse(legacy(r.Name, r.ProjectId, r.Zone, "", ""), 4)
	if err != nil {
		return nil, err
	}
	if a.location == "-" {
		return nil, status.Error(codes.InvalidArgument, "A zone or region is required.")
	}
	versions := []string{Version, previousVersion}
	out := &pb.ServerConfig{DefaultClusterVersion: Version, ValidMasterVersions: versions, ValidNodeVersions: versions,
		DefaultImageType: "COS_CONTAINERD", ValidImageTypes: []string{"COS_CONTAINERD", "UBUNTU_CONTAINERD"}}
	for _, channel := range []pb.ReleaseChannel_Channel{pb.ReleaseChannel_RAPID, pb.ReleaseChannel_REGULAR, pb.ReleaseChannel_STABLE, pb.ReleaseChannel_EXTENDED} {
		out.Channels = append(out.Channels, &pb.ServerConfig_ReleaseChannelConfig{Channel: channel, DefaultVersion: Version, ValidVersions: versions})
	}
	return out, nil
}

func (s *Service) GetJSONWebKeys(ctx context.Context, r *pb.GetJSONWebKeysRequest) (*pb.GetJSONWebKeysResponse, error) {
	a, err := s.parse(r.Parent, 6)
	if err != nil {
		return nil, err
	}
	c, err := s.GetCluster(ctx, &pb.GetClusterRequest{Name: r.Parent})
	if err != nil {
		return nil, err
	}
	runtime, ok := s.runtime.(interface {
		JSONWebKeys(context.Context, string, *pb.Cluster) (*pb.GetJSONWebKeysResponse, error)
	})
	if !ok {
		return &pb.GetJSONWebKeysResponse{}, nil
	}
	return runtime.JSONWebKeys(ctx, a.project, c)
}
