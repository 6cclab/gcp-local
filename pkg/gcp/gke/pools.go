package gke

import (
	"context"
	"fmt"
	"maps"
	"slices"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/util/validation"
)

func initPool(c *pb.Cluster, p *pb.NodePool) error {
	if !resourceName.MatchString(p.GetName()) {
		return status.Error(codes.InvalidArgument, "Invalid node pool name.")
	}
	if p.InitialNodeCount < 0 {
		return status.Error(codes.InvalidArgument, "Node count must be non-negative.")
	}
	version, err := resolveVersion(p.Version, c.CurrentMasterVersion)
	if err != nil {
		return err
	}
	p.Version, p.SelfLink, p.Status = version, c.SelfLink+"/nodePools/"+p.Name, pb.NodePool_PROVISIONING
	if p.Config == nil {
		p.Config = &pb.NodeConfig{}
	}
	if p.Config.MachineType == "" {
		p.Config.MachineType = "e2-medium"
	}
	if p.Config.ImageType == "" {
		p.Config.ImageType = "COS_CONTAINERD"
	}
	if p.Config.DiskSizeGb == 0 {
		p.Config.DiskSizeGb = 100
	}
	if p.Config.DiskType == "" {
		p.Config.DiskType = "pd-balanced"
	}
	if p.Config.ServiceAccount == "" {
		p.Config.ServiceAccount = "default"
	}
	if len(p.Locations) == 0 {
		p.Locations = slices.Clone(c.Locations)
	}
	if p.Management == nil {
		p.Management = &pb.NodeManagement{AutoRepair: true, AutoUpgrade: true}
	}
	return validateNodeConfig(p.Config)
}

func validateNodeConfig(config *pb.NodeConfig) error {
	for key, value := range config.GetLabels() {
		if len(validation.IsQualifiedName(key)) != 0 || len(validation.IsValidLabelValue(value)) != 0 {
			return status.Errorf(codes.InvalidArgument, "Invalid node label %q.", key)
		}
	}
	for _, taint := range config.GetTaints() {
		if len(validation.IsQualifiedName(taint.GetKey())) != 0 || len(validation.IsValidLabelValue(taint.GetValue())) != 0 || (taint.GetEffect() != pb.NodeTaint_NO_SCHEDULE && taint.GetEffect() != pb.NodeTaint_PREFER_NO_SCHEDULE && taint.GetEffect() != pb.NodeTaint_NO_EXECUTE) {
			return status.Errorf(codes.InvalidArgument, "Invalid node taint %q.", taint.GetKey())
		}
	}
	return nil
}

func capMessage(count, cap int32) string {
	if count <= cap {
		return ""
	}
	return fmt.Sprintf("Requested %d nodes. gke.max_nodes_per_pool limits this pool to %d local nodes.", count, cap)
}

func poolAt(c *pb.Cluster, name string) (int, *pb.NodePool, error) {
	for i, pool := range c.NodePools {
		if pool.Name == name {
			return i, pool, nil
		}
	}
	return -1, nil, status.Errorf(codes.NotFound, "Node pool %s not found.", name)
}

func (s *Service) CreateNodePool(_ context.Context, r *pb.CreateNodePoolRequest) (*pb.Operation, error) {
	a, err := s.parse(legacy(r.Parent, r.ProjectId, r.Zone, r.ClusterId, ""), 6)
	if err != nil {
		return nil, err
	}
	if r.NodePool == nil {
		return nil, status.Error(codes.InvalidArgument, "Node pool is required.")
	}
	return s.mutate(a, pb.Operation_CREATE_NODE_POOL, "/nodePools/"+r.NodePool.Name, pb.Cluster_RECONCILING, func(c *clusterState) error {
		if c.Spec.GetAutopilot().GetEnabled() {
			return status.Error(codes.InvalidArgument, "Autopilot clusters do not support creating node pools.")
		}
		p := proto.CloneOf(r.NodePool)
		if _, _, err := poolAt(c.Spec, p.Name); err == nil {
			return status.Errorf(codes.AlreadyExists, "Node pool %s already exists.", p.Name)
		}
		if err := initPool(c.Spec, p); err != nil {
			return err
		}
		p.InstanceGroupUrls = groupURLs(a.project, c.Spec, p)
		c.Spec.NodePools = append(c.Spec.NodePools, p)
		return nil
	})
}

func (s *Service) GetNodePool(ctx context.Context, r *pb.GetNodePoolRequest) (*pb.NodePool, error) {
	a, err := s.parse(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, r.NodePoolId), 8)
	if err != nil {
		return nil, err
	}
	c, err := s.GetCluster(ctx, &pb.GetClusterRequest{Name: legacy("", a.project, a.location, a.cluster, "")})
	if err != nil {
		return nil, err
	}
	_, p, err := poolAt(c, a.pool)
	return p, err
}

func (s *Service) ListNodePools(ctx context.Context, r *pb.ListNodePoolsRequest) (*pb.ListNodePoolsResponse, error) {
	c, err := s.GetCluster(ctx, &pb.GetClusterRequest{Name: legacy(r.Parent, r.ProjectId, r.Zone, r.ClusterId, "")})
	if err != nil {
		return nil, err
	}
	return &pb.ListNodePoolsResponse{NodePools: c.NodePools}, nil
}

type poolChange func(*clusterState, int, *pb.NodePool) error

func (s *Service) changePool(name string, kind pb.Operation_Type, state pb.NodePool_Status, apply poolChange) (*pb.Operation, error) {
	a, err := s.parse(name, 8)
	if err != nil {
		return nil, err
	}
	return s.mutate(a, kind, "/nodePools/"+a.pool, pb.Cluster_RECONCILING, func(c *clusterState) error {
		i, p, err := poolAt(c.Spec, a.pool)
		if err != nil {
			return err
		}
		p.Status = state
		return apply(c, i, p)
	})
}

func (s *Service) DeleteNodePool(_ context.Context, r *pb.DeleteNodePoolRequest) (*pb.Operation, error) {
	return s.changePool(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, r.NodePoolId), pb.Operation_DELETE_NODE_POOL, pb.NodePool_STOPPING,
		func(c *clusterState, i int, _ *pb.NodePool) error {
			resetPoolCount(c, c.Spec.NodePools[i].Name)
			c.RemovingPool = c.Spec.NodePools[i]
			c.Spec.NodePools = slices.Delete(c.Spec.NodePools, i, i+1)
			return nil
		})
}

func (s *Service) SetNodePoolSize(_ context.Context, r *pb.SetNodePoolSizeRequest) (*pb.Operation, error) {
	return s.changePool(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, r.NodePoolId), pb.Operation_SET_NODE_POOL_SIZE, pb.NodePool_RECONCILING,
		func(c *clusterState, _ int, p *pb.NodePool) error {
			resetPoolCount(c, p.Name)
			if r.NodeCount < 0 {
				return status.Error(codes.InvalidArgument, "Node count must be non-negative.")
			}
			p.InitialNodeCount = r.NodeCount
			return nil
		})
}

func (s *Service) SetNodePoolAutoscaling(_ context.Context, r *pb.SetNodePoolAutoscalingRequest) (*pb.Operation, error) {
	return s.changePool(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, r.NodePoolId), pb.Operation_UPDATE_CLUSTER, pb.NodePool_RECONCILING,
		func(c *clusterState, _ int, p *pb.NodePool) error {
			if !r.GetAutoscaling().GetEnabled() {
				if count, ok := c.PoolCounts[p.Name]; ok {
					p.InitialNodeCount = count
				}
				resetPoolCount(c, p.Name)
			}
			p.Autoscaling = proto.CloneOf(r).Autoscaling
			return nil
		})
}

func (s *Service) SetNodePoolManagement(_ context.Context, r *pb.SetNodePoolManagementRequest) (*pb.Operation, error) {
	return s.changePool(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, r.NodePoolId), pb.Operation_SET_NODE_POOL_MANAGEMENT, pb.NodePool_RECONCILING,
		func(_ *clusterState, _ int, p *pb.NodePool) error {
			p.Management = proto.CloneOf(r).Management
			return nil
		})
}

func (s *Service) UpdateNodePool(_ context.Context, r *pb.UpdateNodePoolRequest) (*pb.Operation, error) {
	return s.changePool(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, r.NodePoolId), pb.Operation_UPGRADE_NODES, pb.NodePool_RECONCILING,
		func(c *clusterState, _ int, p *pb.NodePool) error {
			update := proto.CloneOf(r)
			if update.NodeVersion != "" {
				version, err := resolveVersion(update.NodeVersion, c.Spec.CurrentMasterVersion)
				if err != nil {
					return err
				}
				p.Version = version
			}
			config := p.Config
			if update.Labels != nil {
				config.Labels = update.Labels.Labels
			}
			if update.Taints != nil {
				config.Taints = update.Taints.Taints
			}
			if update.ImageType != "" {
				config.ImageType = update.ImageType
			}
			if update.MachineType != "" {
				config.MachineType = update.MachineType
			}
			if update.DiskType != "" {
				config.DiskType = update.DiskType
			}
			if update.DiskSizeGb > 0 {
				config.DiskSizeGb = int32(update.DiskSizeGb)
			}
			if update.Tags != nil {
				config.Tags = update.Tags.Tags
			}
			if update.ResourceLabels != nil {
				config.ResourceLabels = update.ResourceLabels.Labels
			}
			if update.Locations != nil {
				p.Locations = update.Locations
			}
			if update.UpgradeSettings != nil {
				p.UpgradeSettings = update.UpgradeSettings
			}
			if update.WorkloadMetadataConfig != nil {
				config.WorkloadMetadataConfig = update.WorkloadMetadataConfig
			}
			if update.KubeletConfig != nil {
				config.KubeletConfig = update.KubeletConfig
			}
			if update.LinuxNodeConfig != nil {
				config.LinuxNodeConfig = update.LinuxNodeConfig
			}
			if update.NodeNetworkConfig != nil {
				p.NetworkConfig = update.NodeNetworkConfig
			}
			if update.GcfsConfig != nil {
				config.GcfsConfig = update.GcfsConfig
			}
			if update.Gvnic != nil {
				config.Gvnic = update.Gvnic
			}
			if update.ConfidentialNodes != nil {
				config.ConfidentialNodes = update.ConfidentialNodes
			}
			if update.FastSocket != nil {
				config.FastSocket = update.FastSocket
			}
			if update.LoggingConfig != nil {
				config.LoggingConfig = update.LoggingConfig
			}
			return validateNodeConfig(config)
		})
}

func (s *Service) RollbackNodePoolUpgrade(_ context.Context, r *pb.RollbackNodePoolUpgradeRequest) (*pb.Operation, error) {
	return s.changePool(legacy(r.Name, r.ProjectId, r.Zone, r.ClusterId, r.NodePoolId), pb.Operation_UPGRADE_NODES, pb.NodePool_RECONCILING,
		func(c *clusterState, _ int, p *pb.NodePool) error {
			if c.PreviousVersions[p.Name] == "" {
				return status.Error(codes.FailedPrecondition, "No node pool upgrade to roll back.")
			}
			p.Version = c.PreviousVersions[p.Name]
			return nil
		})
}

func resetPoolCount(c *clusterState, name string) {
	c.PoolCounts, c.IdleSince = maps.Clone(c.PoolCounts), maps.Clone(c.IdleSince)
	delete(c.PoolCounts, name)
	delete(c.IdleSince, name)
}
