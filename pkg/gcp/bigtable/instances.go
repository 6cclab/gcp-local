package bigtable

// The Instance Admin API: instances, clusters, app profiles and their
// IAM policies, stored in the project's database. Operations finish before
// they're returned, as Terraform and the client libraries poll them anyway.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"regexp"
	"strings"

	"cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iampolicy"
	"github.com/6cclab/stackyard/pkg/gcp/rest"
)

// ---- Names ----

var (
	instanceIDPattern   = regexp.MustCompile(`^[a-z][-a-z0-9]{5,32}$`)
	clusterIDPattern    = regexp.MustCompile(`^[a-z][-a-z0-9]{5,29}$`)
	appProfileIDPattern = regexp.MustCompile(`^[_a-zA-Z0-9][-_.a-zA-Z0-9]*$`)
	tableIDPattern      = regexp.MustCompile(`^[_a-zA-Z0-9][-_.a-zA-Z0-9]*$`)
)

type instanceName struct{ Project, Instance string }

func (n instanceName) String() string { return "projects/" + n.Project + "/instances/" + n.Instance }

// parseProject checks projects/P and returns P.
func parseProject(name string) (string, error) {
	p := strings.Split(name, "/")
	if len(p) != 2 || p[0] != "projects" || p[1] == "" {
		return "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID.", name)
	}
	if err := gcplocal.ValidateProjectID(p[1]); err != nil {
		return "", status.Error(codes.InvalidArgument, err.Error())
	}
	return p[1], nil
}

// parseInstance checks projects/P/instances/I.
func parseInstance(name string) (instanceName, error) {
	p := strings.Split(name, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "instances" || p[3] == "" {
		return instanceName{}, status.Errorf(codes.InvalidArgument, "Invalid instance name %q: use projects/PROJECT_ID/instances/INSTANCE_ID.", name)
	}
	if err := gcplocal.ValidateProjectID(p[1]); err != nil {
		return instanceName{}, status.Error(codes.InvalidArgument, err.Error())
	}
	return instanceName{p[1], p[3]}, nil
}

// parseChild checks projects/P/instances/I/{collection}/ID.
func parseChild(name, collection string) (instanceName, string, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != collection || p[5] == "" {
		return instanceName{}, "", status.Errorf(codes.InvalidArgument, "Invalid name %q: use projects/PROJECT_ID/instances/INSTANCE_ID/%s/ID.", name, collection)
	}
	n, err := parseInstance(strings.Join(p[:4], "/"))
	return n, p[5], err
}

type tableName struct{ Project string }

// parseTable checks projects/P/instances/I/tables/T.
func parseTable(name string) (tableName, bool) {
	n, id, err := parseChild(name, "tables")
	return tableName{n.Project}, err == nil && tableIDPattern.MatchString(id)
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- Storage ----

// load reads a stored resource into m; ok is false when there's none.
func load(db *sql.DB, table, name string, m proto.Message) (bool, error) {
	var spec string
	err := db.QueryRow(`SELECT spec FROM `+table+` WHERE name = ?`, name).Scan(&spec)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, protojson.Unmarshal([]byte(spec), m)
}

func save(db *sql.DB, table, name string, m proto.Message) error {
	data, err := protojson.Marshal(m)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO `+table+` (name, spec) VALUES (?, ?) ON CONFLICT (name) DO UPDATE SET spec = excluded.spec`, name, string(data))
	return err
}

// list reads the stored resources whose names start with prefix, in name order.
func list[T proto.Message](db *sql.DB, table, prefix string, newT func() T) ([]T, error) {
	rows, err := db.Query(`SELECT spec FROM `+table+` WHERE name > ? AND name < ? ORDER BY name`, prefix, prefix+"\xff")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return nil, err
		}
		m := newT()
		if err := protojson.Unmarshal([]byte(spec), m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// instanceLocked reads an instance, or fails with NotFound.
func (s *Service) instanceLocked(n instanceName) (*sql.DB, *adminpb.Instance, error) {
	db, err := s.db(n.Project)
	if err != nil {
		return nil, nil, err
	}
	inst := &adminpb.Instance{}
	if found, err := load(db, "bt_instances", n.String(), inst); err != nil {
		return nil, nil, err
	} else if !found {
		return db, nil, status.Errorf(codes.NotFound, "Instance %s not found.", n.String())
	}
	return db, inst, nil
}

func (s *Service) clustersLocked(db *sql.DB, n instanceName) ([]*adminpb.Cluster, error) {
	return list(db, "bt_clusters", n.String()+"/clusters/", func() *adminpb.Cluster { return &adminpb.Cluster{} })
}

// doneOp records a finished operation under an instance.
func (s *Service) doneOp(db *sql.DB, n instanceName, md, res proto.Message) (*longrunningpb.Operation, error) {
	mda, err := anypb.New(md)
	if err != nil {
		return nil, err
	}
	op := &longrunningpb.Operation{Name: n.String() + "/operations/" + randomHex(8), Metadata: mda}
	if err := s.SaveLocked(db, op); err != nil {
		return nil, err
	}
	return op, s.FinishLocked(db, op, res, nil)
}

// ---- Instances ----

func (s *Service) CreateInstance(_ context.Context, r *adminpb.CreateInstanceRequest) (*longrunningpb.Operation, error) {
	project, err := parseProject(r.GetParent())
	if err != nil {
		return nil, err
	}
	if !instanceIDPattern.MatchString(r.GetInstanceId()) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid instance ID %q: use 6 to 33 lowercase letters, digits or hyphens, starting with a letter.", r.GetInstanceId())
	}
	n := instanceName{project, r.GetInstanceId()}
	in := r.GetInstance()
	if in.GetDisplayName() == "" {
		return nil, status.Error(codes.InvalidArgument, "The instance needs a display_name.")
	}
	if len(r.GetClusters()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "The instance needs at least one cluster.")
	}
	inst := proto.Clone(in).(*adminpb.Instance)
	inst.Name = n.String()
	inst.State = adminpb.Instance_READY
	inst.CreateTime = timestamppb.New(s.opts.Now())
	if inst.Type == adminpb.Instance_TYPE_UNSPECIFIED {
		inst.Type = adminpb.Instance_PRODUCTION
	}
	if inst.Edition == adminpb.Instance_EDITION_UNSPECIFIED {
		inst.Edition = adminpb.Instance_ENTERPRISE
	}
	if inst.Type == adminpb.Instance_DEVELOPMENT && len(r.GetClusters()) > 1 {
		return nil, status.Error(codes.InvalidArgument, "A DEVELOPMENT instance has one cluster. Use a PRODUCTION instance for more.")
	}
	var clusters []*adminpb.Cluster
	for id, c := range r.GetClusters() {
		cl, err := s.newCluster(n, id, c)
		if err != nil {
			return nil, err
		}
		clusters = append(clusters, cl)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, existing, err := s.instanceLocked(n)
	if existing != nil {
		return nil, status.Errorf(codes.AlreadyExists, "Instance %s already exists.", n.String())
	}
	if db == nil {
		return nil, err
	}
	if err := save(db, "bt_instances", inst.Name, inst); err != nil {
		return nil, err
	}
	for _, cl := range clusters {
		if err := save(db, "bt_clusters", cl.Name, cl); err != nil {
			return nil, err
		}
	}
	now := timestamppb.New(s.opts.Now())
	return s.doneOp(db, n, &adminpb.CreateInstanceMetadata{OriginalRequest: r, RequestTime: now, FinishTime: now}, inst)
}

func (s *Service) GetInstance(_ context.Context, r *adminpb.GetInstanceRequest) (*adminpb.Instance, error) {
	n, err := parseInstance(r.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, inst, err := s.instanceLocked(n)
	return inst, err
}

func (s *Service) ListInstances(_ context.Context, r *adminpb.ListInstancesRequest) (*adminpb.ListInstancesResponse, error) {
	project, err := parseProject(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.db(project)
	if err != nil {
		return nil, err
	}
	insts, err := list(db, "bt_instances", r.GetParent()+"/instances/", func() *adminpb.Instance { return &adminpb.Instance{} })
	return &adminpb.ListInstancesResponse{Instances: insts}, err
}

// UpdateInstance replaces an instance's display name, type and labels.
func (s *Service) UpdateInstance(_ context.Context, in *adminpb.Instance) (*adminpb.Instance, error) {
	n, err := parseInstance(in.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, cur, err := s.instanceLocked(n)
	if err != nil {
		return nil, err
	}
	paths := []string{"display_name", "labels"}
	if in.Type != adminpb.Instance_TYPE_UNSPECIFIED {
		paths = append(paths, "type")
	}
	if err := s.applyInstance(db, n, cur, in, paths); err != nil {
		return nil, err
	}
	return cur, nil
}

func (s *Service) PartialUpdateInstance(_ context.Context, r *adminpb.PartialUpdateInstanceRequest) (*longrunningpb.Operation, error) {
	n, err := parseInstance(r.GetInstance().GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, cur, err := s.instanceLocked(n)
	if err != nil {
		return nil, err
	}
	if err := s.applyInstance(db, n, cur, r.GetInstance(), snake(r.GetUpdateMask().GetPaths())); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.opts.Now())
	return s.doneOp(db, n, &adminpb.UpdateInstanceMetadata{OriginalRequest: r, RequestTime: now, FinishTime: now}, cur)
}

// applyInstance changes cur by the masked fields of in and saves it.
func (s *Service) applyInstance(db *sql.DB, n instanceName, cur, in *adminpb.Instance, paths []string) error {
	prev := cur.Type
	if err := rest.ApplyMask(cur, in, paths, "name", "state", "create_time"); err != nil {
		return err
	}
	if cur.DisplayName == "" {
		return status.Error(codes.InvalidArgument, "The instance needs a display_name.")
	}
	if cur.Type == adminpb.Instance_TYPE_UNSPECIFIED {
		cur.Type = prev
	}
	if prev == adminpb.Instance_PRODUCTION && cur.Type == adminpb.Instance_DEVELOPMENT {
		return status.Error(codes.InvalidArgument, "A PRODUCTION instance can't become a DEVELOPMENT instance.")
	}
	return save(db, "bt_instances", cur.Name, cur)
}

func (s *Service) DeleteInstance(_ context.Context, r *adminpb.DeleteInstanceRequest) (*emptypb.Empty, error) {
	n, err := parseInstance(r.GetName())
	if err != nil {
		return nil, err
	}
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tables, err := s.deleteInstance(n)
	if err != nil {
		return nil, err
	}

	s.forgetRows(n.String())
	s.dropTables(tables)
	return &emptypb.Empty{}, nil
}

func (s *Service) deleteInstance(n instanceName) ([]*adminpb.Table, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, err := s.instanceLocked(n)
	if err != nil {
		return nil, err
	}
	prefix := n.String() + "/"
	tables, err := list(db, "bt_tables", prefix+"tables/", func() *adminpb.Table { return &adminpb.Table{} })
	if err != nil {
		return nil, err
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, table := range []string{"bt_instances", "bt_clusters", "bt_app_profiles", "bt_tables", "bt_operations"} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE name=? OR substr(name,1,?)=?`, n.String(), len(prefix), prefix); err != nil {
			return nil, err
		}
	}
	if err := gcplocal.DeleteResourceTree(tx, n.String()); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM bt_changes WHERE substr(table_name,1,?)=?`, len(prefix), prefix); err != nil {
		return nil, err
	}
	return tables, tx.Commit()
}

// ---- Clusters ----

// newCluster checks a cluster the caller gave and fills what Bigtable fills.
func (s *Service) newCluster(n instanceName, id string, in *adminpb.Cluster) (*adminpb.Cluster, error) {
	if !clusterIDPattern.MatchString(id) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid cluster ID %q: use 6 to 30 lowercase letters, digits or hyphens, starting with a letter.", id)
	}
	c := proto.Clone(in).(*adminpb.Cluster)
	c.Name = n.String() + "/clusters/" + id
	prefix := "projects/" + n.Project + "/locations/"
	if loc, ok := strings.CutPrefix(c.Location, prefix); !ok || loc == "" || strings.Contains(loc, "/") {
		return nil, status.Errorf(codes.InvalidArgument, "Cluster %s needs a location like %sus-central1-b.", id, prefix)
	}
	c.State = adminpb.Cluster_READY
	if c.DefaultStorageType == adminpb.StorageType_STORAGE_TYPE_UNSPECIFIED {
		c.DefaultStorageType = adminpb.StorageType_SSD
	}
	if c.NodeScalingFactor == adminpb.Cluster_NODE_SCALING_FACTOR_UNSPECIFIED {
		c.NodeScalingFactor = adminpb.Cluster_NODE_SCALING_FACTOR_1X
	}
	return c, normalizeNodes(c)
}

// normalizeNodes checks a cluster's size: a number of nodes or autoscaling,
// not both. A cluster with neither gets one node (Bigtable picks the number
// from the data it holds, which an empty emulator can't).
func normalizeNodes(c *adminpb.Cluster) error {
	as := c.GetClusterConfig().GetClusterAutoscalingConfig()
	if as == nil {
		if c.ServeNodes < 0 {
			return status.Errorf(codes.InvalidArgument, "serve_nodes of %s can't be negative.", c.Name)
		}
		if c.ServeNodes == 0 {
			c.ServeNodes = 1
		}
		return nil
	}
	lim := as.GetAutoscalingLimits()
	if lim.GetMinServeNodes() < 1 || lim.GetMaxServeNodes() < lim.GetMinServeNodes() {
		return status.Errorf(codes.InvalidArgument, "Autoscaling for %s needs min_serve_nodes of at least 1 and a max_serve_nodes that isn't below it.", c.Name)
	}
	if t := as.GetAutoscalingTargets(); t.GetCpuUtilizationPercent() < 10 || t.GetCpuUtilizationPercent() > 80 {
		return status.Errorf(codes.InvalidArgument, "Autoscaling for %s needs a cpu_utilization_percent between 10 and 80.", c.Name)
	}
	c.ServeNodes = lim.MinServeNodes
	return nil
}

func (s *Service) CreateCluster(_ context.Context, r *adminpb.CreateClusterRequest) (*longrunningpb.Operation, error) {
	n, err := parseInstance(r.GetParent())
	if err != nil {
		return nil, err
	}
	c, err := s.newCluster(n, r.GetClusterId(), r.GetCluster())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, inst, err := s.instanceLocked(n)
	if err != nil {
		return nil, err
	}
	existing, err := s.clustersLocked(db, n)
	if err != nil {
		return nil, err
	}
	for _, e := range existing {
		if e.Name == c.Name {
			return nil, status.Errorf(codes.AlreadyExists, "Cluster %s already exists.", c.Name)
		}
	}
	if inst.Type == adminpb.Instance_DEVELOPMENT {
		return nil, status.Error(codes.FailedPrecondition, "A DEVELOPMENT instance has one cluster. Make the instance PRODUCTION to add another.")
	}
	if err := save(db, "bt_clusters", c.Name, c); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.opts.Now())
	return s.doneOp(db, n, &adminpb.CreateClusterMetadata{OriginalRequest: r, RequestTime: now, FinishTime: now}, c)
}

func (s *Service) clusterLocked(name string) (*sql.DB, instanceName, *adminpb.Cluster, error) {
	n, _, err := parseChild(name, "clusters")
	if err != nil {
		return nil, n, nil, err
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, n, nil, err
	}
	c := &adminpb.Cluster{}
	if found, err := load(db, "bt_clusters", name, c); err != nil {
		return nil, n, nil, err
	} else if !found {
		return db, n, nil, status.Errorf(codes.NotFound, "Cluster %s not found.", name)
	}
	return db, n, c, nil
}

func (s *Service) GetCluster(_ context.Context, r *adminpb.GetClusterRequest) (*adminpb.Cluster, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, c, err := s.clusterLocked(r.GetName())
	return c, err
}

// ListClusters lists an instance's clusters; the instance "-" means all of
// the project's.
func (s *Service) ListClusters(_ context.Context, r *adminpb.ListClustersRequest) (*adminpb.ListClustersResponse, error) {
	p := strings.Split(r.GetParent(), "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) == 4 && p[2] == "instances" && p[3] == "-" {
		project, err := parseProject(strings.Join(p[:2], "/"))
		if err != nil {
			return nil, err
		}
		db, err := s.db(project)
		if err != nil {
			return nil, err
		}
		all, err := list(db, "bt_clusters", "projects/"+project+"/instances/", func() *adminpb.Cluster { return &adminpb.Cluster{} })
		return &adminpb.ListClustersResponse{Clusters: all}, err
	}
	n, err := parseInstance(r.GetParent())
	if err != nil {
		return nil, err
	}
	db, _, err := s.instanceLocked(n)
	if err != nil {
		return nil, err
	}
	cs, err := s.clustersLocked(db, n)
	return &adminpb.ListClustersResponse{Clusters: cs}, err
}

// UpdateCluster changes a cluster's number of nodes. Autoscaling is changed
// with PartialUpdateCluster.
func (s *Service) UpdateCluster(_ context.Context, in *adminpb.Cluster) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, cur, err := s.clusterLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	if cur.GetClusterConfig().GetClusterAutoscalingConfig() != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Cluster %s uses autoscaling, so its serve_nodes can't be set. Change the autoscaling limits instead.", cur.Name)
	}
	cur.ServeNodes = in.ServeNodes
	if err := normalizeNodes(cur); err != nil {
		return nil, err
	}
	if err := save(db, "bt_clusters", cur.Name, cur); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.opts.Now())
	return s.doneOp(db, n, &adminpb.UpdateClusterMetadata{OriginalRequest: in, RequestTime: now, FinishTime: now}, cur)
}

func (s *Service) PartialUpdateCluster(_ context.Context, r *adminpb.PartialUpdateClusterRequest) (*longrunningpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, cur, err := s.clusterLocked(r.GetCluster().GetName())
	if err != nil {
		return nil, err
	}
	next := proto.Clone(cur).(*adminpb.Cluster)
	if err := rest.ApplyMask(next, r.GetCluster(), snake(r.GetUpdateMask().GetPaths()),
		"name", "location", "state", "default_storage_type", "encryption_config"); err != nil {
		return nil, err
	}
	if next.GetClusterConfig().GetClusterAutoscalingConfig() != nil && next.ServeNodes != cur.ServeNodes && cur.GetClusterConfig().GetClusterAutoscalingConfig() != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Cluster %s uses autoscaling, so its serve_nodes can't be set. Change the autoscaling limits instead.", cur.Name)
	}
	if err := normalizeNodes(next); err != nil {
		return nil, err
	}
	if err := save(db, "bt_clusters", next.Name, next); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.opts.Now())
	return s.doneOp(db, n, &adminpb.PartialUpdateClusterMetadata{OriginalRequest: r, RequestTime: now, FinishTime: now}, next)
}

func (s *Service) DeleteCluster(_ context.Context, r *adminpb.DeleteClusterRequest) (*emptypb.Empty, error) {
	s.resourceMu.Lock()
	defer s.resourceMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, _, err := s.clusterLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	all, err := s.clustersLocked(db, n)
	if err != nil {
		return nil, err
	}
	if len(all) == 1 {
		return nil, status.Error(codes.FailedPrecondition, "This is the instance's last cluster. Delete the instance instead.")
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM bt_clusters WHERE name=?`, r.GetName()); err != nil {
		return nil, err
	}
	if err := gcplocal.DeleteResourceTree(tx, r.GetName()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, tx.Commit()
}

// ---- App profiles ----

// checkAppProfile validates a profile's routing against the instance's
// clusters and fills the isolation default.
func (s *Service) checkAppProfile(db *sql.DB, n instanceName, p *adminpb.AppProfile) error {
	clusters, err := s.clustersLocked(db, n)
	if err != nil {
		return err
	}
	has := func(id string) bool {
		for _, c := range clusters {
			if c.Name == n.String()+"/clusters/"+id {
				return true
			}
		}
		return false
	}
	switch rp := p.RoutingPolicy.(type) {
	case *adminpb.AppProfile_MultiClusterRoutingUseAny_:
		for _, id := range rp.MultiClusterRoutingUseAny.GetClusterIds() {
			if !has(id) {
				return status.Errorf(codes.InvalidArgument, "Cluster %s isn't in instance %s.", id, n.Instance)
			}
		}
	case *adminpb.AppProfile_SingleClusterRouting_:
		if !has(rp.SingleClusterRouting.GetClusterId()) {
			return status.Errorf(codes.InvalidArgument, "Cluster %q isn't in instance %s.", rp.SingleClusterRouting.GetClusterId(), n.Instance)
		}
	default:
		return status.Error(codes.InvalidArgument, "The app profile needs a routing policy: multi_cluster_routing_use_any or single_cluster_routing.")
	}
	if p.Isolation == nil {
		p.Isolation = &adminpb.AppProfile_StandardIsolation_{StandardIsolation: &adminpb.AppProfile_StandardIsolation{Priority: adminpb.AppProfile_PRIORITY_HIGH}}
	}
	return nil
}

func (s *Service) CreateAppProfile(_ context.Context, r *adminpb.CreateAppProfileRequest) (*adminpb.AppProfile, error) {
	n, err := parseInstance(r.GetParent())
	if err != nil {
		return nil, err
	}
	if !appProfileIDPattern.MatchString(r.GetAppProfileId()) {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid app profile ID %q: use letters, digits, and _ - . characters.", r.GetAppProfileId())
	}
	p := proto.Clone(r.GetAppProfile()).(*adminpb.AppProfile)
	p.Name = n.String() + "/appProfiles/" + r.GetAppProfileId()
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, err := s.instanceLocked(n)
	if err != nil {
		return nil, err
	}
	if found, err := load(db, "bt_app_profiles", p.Name, &adminpb.AppProfile{}); err != nil {
		return nil, err
	} else if found {
		return nil, status.Errorf(codes.AlreadyExists, "App profile %s already exists.", p.Name)
	}
	if err := s.checkAppProfile(db, n, p); err != nil {
		return nil, err
	}
	p.Etag = randomHex(8)
	return p, save(db, "bt_app_profiles", p.Name, p)
}

func (s *Service) appProfileLocked(name string) (*sql.DB, instanceName, *adminpb.AppProfile, error) {
	n, _, err := parseChild(name, "appProfiles")
	if err != nil {
		return nil, n, nil, err
	}
	db, err := s.db(n.Project)
	if err != nil {
		return nil, n, nil, err
	}
	p := &adminpb.AppProfile{}
	if found, err := load(db, "bt_app_profiles", name, p); err != nil {
		return nil, n, nil, err
	} else if !found {
		return db, n, nil, status.Errorf(codes.NotFound, "App profile %s not found.", name)
	}
	return db, n, p, nil
}

func (s *Service) GetAppProfile(_ context.Context, r *adminpb.GetAppProfileRequest) (*adminpb.AppProfile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, p, err := s.appProfileLocked(r.GetName())
	return p, err
}

func (s *Service) ListAppProfiles(_ context.Context, r *adminpb.ListAppProfilesRequest) (*adminpb.ListAppProfilesResponse, error) {
	n, err := parseInstance(r.GetParent())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, err := s.instanceLocked(n)
	if err != nil {
		return nil, err
	}
	ps, err := list(db, "bt_app_profiles", n.String()+"/appProfiles/", func() *adminpb.AppProfile { return &adminpb.AppProfile{} })
	return &adminpb.ListAppProfilesResponse{AppProfiles: ps}, err
}

func (s *Service) UpdateAppProfile(_ context.Context, r *adminpb.UpdateAppProfileRequest) (*longrunningpb.Operation, error) {
	in := r.GetAppProfile()
	s.mu.Lock()
	defer s.mu.Unlock()
	db, n, cur, err := s.appProfileLocked(in.GetName())
	if err != nil {
		return nil, err
	}
	if in.Etag != "" && in.Etag != cur.Etag {
		return nil, status.Errorf(codes.Aborted, "App profile %s has changed since you read it. Read it again and retry.", in.Name)
	}
	next := proto.Clone(cur).(*adminpb.AppProfile)
	if err := rest.ApplyMask(next, in, snake(r.GetUpdateMask().GetPaths()), "name", "etag"); err != nil {
		return nil, err
	}
	if err := s.checkAppProfile(db, n, next); err != nil {
		return nil, err
	}
	next.Etag = randomHex(8)
	if err := save(db, "bt_app_profiles", next.Name, next); err != nil {
		return nil, err
	}
	return s.doneOp(db, n, &adminpb.UpdateAppProfileMetadata{}, next)
}

func (s *Service) DeleteAppProfile(_ context.Context, r *adminpb.DeleteAppProfileRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, _, _, err := s.appProfileLocked(r.GetName())
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`DELETE FROM bt_app_profiles WHERE name = ?`, r.GetName())
	return &emptypb.Empty{}, err
}

// ---- IAM ----

// iamLocked checks that a policy's resource is an existing instance.
func (s *Service) iamLocked(resource string) (*sql.DB, error) {
	n, err := parseInstance(resource)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Invalid resource %q: gcp-local keeps IAM policies on instances (projects/PROJECT_ID/instances/INSTANCE_ID).", resource)
	}
	db, _, err := s.instanceLocked(n)
	return db, err
}

func (s *Service) GetIamPolicy(_ context.Context, r *iampb.GetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.iamLocked(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.Get(db, r.GetResource(), nil)
}

func (s *Service) SetIamPolicy(ctx context.Context, r *iampb.SetIamPolicyRequest) (*iampb.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, err := s.iamLocked(r.GetResource())
	if err != nil {
		return nil, err
	}
	return iampolicy.SetChecked(ctx, db, r.GetResource(), r.GetPolicy(), r.GetUpdateMask(), nil)
}

func (s *Service) TestIamPermissions(ctx context.Context, r *iampb.TestIamPermissionsRequest) (*iampb.TestIamPermissionsResponse, error) {
	s.mu.Lock()
	_, err := s.iamLocked(r.GetResource())
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return iampolicy.Test(ctx, r.GetResource(), r.GetPermissions()), nil
}

// snake turns update mask paths from camelCase (REST clients write them
// that way) to snake_case.
func snake(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		var b strings.Builder
		for _, r := range p {
			if r >= 'A' && r <= 'Z' {
				b.WriteByte('_')
				r += 'a' - 'A'
			}
			b.WriteRune(r)
		}
		out[i] = b.String()
	}
	return out
}
