package alloydb

// The rules AlloyDB applies to clusters, instances, users and backups, as
// pure functions.

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var (
	locationPattern = regexp.MustCompile(`^[a-z]+(-[a-z]+)*[0-9]+$`)
	idRule          = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// A PostgreSQL role name AlloyDB accepts for a built-in user.
	userRule = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,62}$`)
)

// ---- Names ----

// clusterName is projects/{project}/locations/{location}/clusters/{id}.
type clusterName struct{ Project, Location, ID string }

func (n clusterName) String() string {
	return "projects/" + n.Project + "/locations/" + n.Location + "/clusters/" + n.ID
}

func parseLocation(parent string) (project, location string, err error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || gcplocal.ValidateProjectID(p[1]) != nil || (p[3] != "-" && !locationPattern.MatchString(p[3])) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/REGION.", parent)
	}
	return p[1], p[3], nil
}

func checkID(kind, id string) error {
	if !idRule.MatchString(id) {
		return status.Errorf(codes.InvalidArgument, "Invalid %s ID %q: use 1 to 63 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen.", kind, id)
	}
	return nil
}

// parseCluster reads a cluster name; its location may be "-" only when
// anyLocation is set (a list across regions).
func parseCluster(name string) (clusterName, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != "clusters" {
		return clusterName{}, status.Errorf(codes.InvalidArgument, "Invalid cluster name %q: use projects/PROJECT_ID/locations/REGION/clusters/CLUSTER_ID.", name)
	}
	project, location, err := parseLocation(strings.Join(p[:4], "/"))
	if err != nil {
		return clusterName{}, err
	}
	if location == "-" {
		return clusterName{}, status.Errorf(codes.InvalidArgument, "Invalid cluster name %q: name a region, not -.", name)
	}
	if err := checkID("cluster", p[5]); err != nil {
		return clusterName{}, err
	}
	return clusterName{project, location, p[5]}, nil
}

// parseChild reads CLUSTER/{collection}/{id}: an instance, a user.
func parseChild(name, collection string) (clusterName, string, error) {
	p := strings.Split(name, "/")
	if len(p) != 8 || p[6] != collection {
		return clusterName{}, "", status.Errorf(codes.InvalidArgument, "Invalid %s name %q: use projects/PROJECT_ID/locations/REGION/clusters/CLUSTER_ID/%s/ID.", strings.TrimSuffix(collection, "s"), name, collection)
	}
	c, err := parseCluster(strings.Join(p[:6], "/"))
	if err != nil {
		return clusterName{}, "", err
	}
	if collection == "instances" {
		if err := checkID("instance", p[7]); err != nil {
			return clusterName{}, "", err
		}
	}
	return c, p[7], nil
}

// backupName is projects/{project}/locations/{location}/backups/{id}.
type backupName struct{ Project, Location, ID string }

func (n backupName) String() string {
	return "projects/" + n.Project + "/locations/" + n.Location + "/backups/" + n.ID
}

func parseBackup(name string) (backupName, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != "backups" {
		return backupName{}, status.Errorf(codes.InvalidArgument, "Invalid backup name %q: use projects/PROJECT_ID/locations/REGION/backups/BACKUP_ID.", name)
	}
	project, location, err := parseLocation(strings.Join(p[:4], "/"))
	if err != nil {
		return backupName{}, err
	}
	if location == "-" {
		return backupName{}, status.Errorf(codes.InvalidArgument, "Invalid backup name %q: name a region, not -.", name)
	}
	if err := checkID("backup", p[5]); err != nil {
		return backupName{}, err
	}
	return backupName{project, location, p[5]}, nil
}

// ---- Versions ----

// versions maps each database version gcp-local runs to its image.
var versions = []struct {
	Version alloydbpb.DatabaseVersion
	Image   string
}{
	{alloydbpb.DatabaseVersion_POSTGRES_13, "postgres:13"},
	{alloydbpb.DatabaseVersion_POSTGRES_14, "postgres:14"},
	{alloydbpb.DatabaseVersion_POSTGRES_15, "postgres:15"},
	{alloydbpb.DatabaseVersion_POSTGRES_16, "postgres:16"},
	{alloydbpb.DatabaseVersion_POSTGRES_17, "postgres:17"},
	{alloydbpb.DatabaseVersion_POSTGRES_18, "postgres:18"},
}

// defaultVersion is what a cluster runs when database_version is empty: the
// default for an existing Terraform configuration.
const defaultVersion = alloydbpb.DatabaseVersion_POSTGRES_16

// PullImages are the images `stackyard gcp pull` fetches ahead of time.
var PullImages = func() []string {
	var out []string
	for _, v := range versions {
		out = append(out, v.Image)
	}
	return out
}()

func imageFor(v alloydbpb.DatabaseVersion) string {
	for _, x := range versions {
		if x.Version == v {
			return x.Image
		}
	}
	return ""
}

func versionNames() string {
	var names []string
	for _, v := range versions {
		names = append(names, v.Version.String())
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// ---- Clusters ----

// initialUserDefault is the account a cluster starts with when the request
// names none, as in AlloyDB.
const initialUserDefault = "postgres"

// newCluster builds the stored cluster from a create request, and returns the
// password of its initial user.
func newCluster(n clusterName, in *alloydbpb.Cluster, now time.Time, uid string) (*alloydbpb.Cluster, string, error) {
	c := &alloydbpb.Cluster{}
	if in != nil {
		c = cloneCluster(in)
	}
	if c.GetMigrationSource() != nil || c.GetCloudsqlBackupRunSource() != nil {
		return nil, "", status.Error(codes.InvalidArgument, "gcp-local can't create a cluster from a migration or a Cloud SQL backup. Restore a cluster from an AlloyDB backup, or create an empty one.")
	}
	if c.GetBackupSource() != nil {
		return nil, "", status.Error(codes.InvalidArgument, "To create a cluster from a backup, call RestoreCluster (restore_backup_source in Terraform), not CreateCluster.")
	}
	if c.ClusterType == alloydbpb.Cluster_SECONDARY || c.SecondaryConfig != nil {
		return nil, "", status.Error(codes.InvalidArgument, "gcp-local doesn't run secondary clusters. Create a primary cluster.")
	}
	if c.DatabaseVersion == alloydbpb.DatabaseVersion_DATABASE_VERSION_UNSPECIFIED {
		c.DatabaseVersion = defaultVersion
	}
	if imageFor(c.DatabaseVersion) == "" {
		return nil, "", status.Errorf(codes.InvalidArgument, "gcp-local runs %s. database_version %v isn't one of them.", versionNames(), c.DatabaseVersion)
	}
	password := c.GetInitialUser().GetPassword()
	user := c.GetInitialUser().GetUser()
	if user == "" {
		user = initialUserDefault
	}
	if !userRule.MatchString(user) || user == localAdmin {
		return nil, "", status.Errorf(codes.InvalidArgument, "Invalid initial_user %q: use letters, digits, underscores, dots and hyphens, starting with a letter or underscore.", user)
	}
	c.InitialUser = &alloydbpb.UserPassword{User: user}
	c.Name, c.Uid = n.String(), uid
	c.State, c.Reconciling = alloydbpb.Cluster_READY, false
	c.ClusterType = alloydbpb.Cluster_PRIMARY
	c.CreateTime, c.UpdateTime, c.DeleteTime = timestamppb.New(now), timestamppb.New(now), nil
	c.Etag, c.Network = "", ""
	if in.GetNetworkConfig().GetNetwork() == "" && in.GetNetwork() != "" {
		c.NetworkConfig = &alloydbpb.Cluster_NetworkConfig{Network: in.GetNetwork()}
	}
	c.EncryptionInfo, c.ContinuousBackupInfo, c.PrimaryConfig = nil, nil, nil
	if c.ContinuousBackupConfig == nil {
		enabled := true
		c.ContinuousBackupConfig = &alloydbpb.ContinuousBackupConfig{Enabled: &enabled, RecoveryWindowDays: 14}
	} else if c.ContinuousBackupConfig.Enabled == nil {
		enabled := true
		c.ContinuousBackupConfig.Enabled = &enabled
	}
	if c.ContinuousBackupConfig.RecoveryWindowDays == 0 {
		c.ContinuousBackupConfig.RecoveryWindowDays = 14
	}
	if c.SubscriptionType == alloydbpb.SubscriptionType_SUBSCRIPTION_TYPE_UNSPECIFIED {
		c.SubscriptionType = alloydbpb.SubscriptionType_STANDARD
	}
	return c, password, checkBackupConfig(c)
}

// updatableCluster are the top-level fields of a cluster an update may
// change: the rest are named by the user at creation or decided by the
// service.
var updatableCluster = []string{
	"display_name", "labels", "annotations", "automated_backup_policy", "continuous_backup_config",
	"network_config", "ssl_config", "encryption_config", "maintenance_update_policy", "maintenance_schedule",
	"psc_config", "subscription_type", "dataplex_config", "initial_user",
}

// ignoredOnUpdate are the fields an update accepts and leaves alone: the
// initial user is made once, when the cluster's server is, and Terraform sends
// it again for a cluster it imported.
var ignoredOnUpdate = []string{"initial_user"}

// appliedPaths are the paths of a mask that change the cluster.
func appliedPaths(paths []string) []string {
	var out []string
	for _, p := range paths {
		top, _, _ := strings.Cut(p, ".")
		if !slices.Contains(ignoredOnUpdate, top) {
			out = append(out, p)
		}
	}
	return out
}

// updatableInstance are the top-level fields of an instance an update may
// change.
var updatableInstance = []string{
	"display_name", "labels", "annotations", "database_flags", "machine_config", "availability_type", "gce_zone",
	"read_pool_config", "query_insights_config", "observability_config", "client_connection_config",
	"network_config", "psc_instance_config", "activation_policy", "connection_pool_config",
}

// checkMask accepts the paths whose top-level field is in allowed.
func checkMask(paths, allowed []string) error {
	for _, p := range paths {
		top, _, _ := strings.Cut(p, ".")
		if !slices.Contains(allowed, top) {
			return status.Errorf(codes.InvalidArgument, "Field %s can't be updated. You can update %s.", p, strings.Join(allowed, ", "))
		}
	}
	return nil
}

// ---- Instances ----

// newInstance builds the stored instance from a create request.
func newInstance(c clusterName, id string, in *alloydbpb.Instance, now time.Time, uid string) (*alloydbpb.Instance, error) {
	inst := &alloydbpb.Instance{}
	if in != nil {
		inst = cloneInstance(in)
	}
	switch inst.InstanceType {
	case alloydbpb.Instance_PRIMARY:
		if inst.ReadPoolConfig != nil {
			return nil, status.Error(codes.InvalidArgument, "read_pool_config is for READ_POOL instances. Remove it from a PRIMARY instance.")
		}
		if inst.MachineConfig == nil {
			inst.MachineConfig = &alloydbpb.Instance_MachineConfig{}
		}
		if inst.MachineConfig.CpuCount == 0 {
			inst.MachineConfig.CpuCount = 2
		}
		if inst.AvailabilityType == alloydbpb.Instance_AVAILABILITY_TYPE_UNSPECIFIED {
			inst.AvailabilityType = alloydbpb.Instance_REGIONAL
		}
	case alloydbpb.Instance_READ_POOL:
		if err := checkNodeCount(inst.GetReadPoolConfig().GetNodeCount()); err != nil {
			return nil, err
		}
		if inst.MachineConfig == nil {
			inst.MachineConfig = &alloydbpb.Instance_MachineConfig{}
		}
		if inst.MachineConfig.CpuCount == 0 {
			inst.MachineConfig.CpuCount = 2
		}
	case alloydbpb.Instance_SECONDARY:
		return nil, status.Error(codes.InvalidArgument, "gcp-local doesn't run secondary instances. Create a PRIMARY or READ_POOL instance.")
	default:
		return nil, status.Error(codes.InvalidArgument, "instance_type is required: use PRIMARY or READ_POOL.")
	}
	if inst.ActivationPolicy == alloydbpb.Instance_ACTIVATION_POLICY_UNSPECIFIED {
		inst.ActivationPolicy = alloydbpb.Instance_ALWAYS
	}
	if _, err := flagArgs(inst.GetDatabaseFlags()); err != nil {
		return nil, err
	}
	if err := checkCPUCount(inst.GetMachineConfig().GetCpuCount()); err != nil {
		return nil, err
	}
	inst.Name, inst.Uid = c.String()+"/instances/"+id, uid
	inst.State, inst.Reconciling = alloydbpb.Instance_CREATING, false
	inst.CreateTime, inst.UpdateTime, inst.DeleteTime = timestamppb.New(now), timestamppb.New(now), nil
	inst.IpAddress, inst.PublicIpAddress, inst.Etag = "", "", ""
	inst.WritableNode, inst.Nodes, inst.OutboundPublicIpAddresses = nil, nil, nil
	return inst, nil
}

func checkCPUCount(count int32) error {
	switch count {
	case 1, 2, 4, 8, 14, 16, 22, 24, 32, 44, 48, 64, 72, 88, 96, 128, 144, 192, 288:
		return nil
	default:
		return status.Errorf(codes.InvalidArgument, "Unsupported cpu_count %d.", count)
	}
}

const maxReadPoolNodes = 20

func checkNodeCount(count int32) error {
	if count < 1 || count > maxReadPoolNodes {
		return status.Errorf(codes.InvalidArgument, "read_pool_config.node_count must be between 1 and %d.", maxReadPoolNodes)
	}
	return nil
}

// address is where clients connect: the host and the port the server
// publishes. AlloyDB's ip_address is an IP alone; the port has nowhere else to
// go in the API, so gcp-local puts it after the IP.
func address(port int) string {
	if port == 0 {
		return ""
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

// ---- Users ----

// localAdmin is the account gcp-local manages the server with. It is never
// listed as a user.
const localAdmin = "gcp_local_admin"

// superRole is the role AlloyDB's initial user belongs to.
const superRole = "alloydbsuperuser"

// checkNewUser validates a create-user request.
func checkNewUser(id string, in *alloydbpb.User) error {
	valid := userRule.MatchString(id)
	if in.GetUserType() == alloydbpb.User_ALLOYDB_IAM_USER {
		valid = iamUsername.MatchString(id) && len(id) <= 63
	}
	if !valid || id == localAdmin || strings.HasPrefix(id, "pg_") {
		return status.Errorf(codes.InvalidArgument, "Invalid user ID %q: use letters, digits, underscores, dots and hyphens, starting with a letter or underscore. Names that start with pg_, and %s, are reserved.", id, localAdmin)
	}
	return checkUserType(in)
}

func checkUserType(in *alloydbpb.User) error {
	if in.GetUserType() == alloydbpb.User_ALLOYDB_IAM_USER && in.GetPassword() != "" {
		return status.Error(codes.InvalidArgument, "IAM database users cannot have a password.")
	}
	return nil
}

// roleChanges are the roles to grant and revoke to take a user from have to
// want. keepExtra leaves the roles that aren't in want.
func roleChanges(have, want []string, keepExtra bool) (grant, revoke []string) {
	for _, r := range want {
		if !slices.Contains(have, r) && !slices.Contains(grant, r) {
			grant = append(grant, r)
		}
	}
	if !keepExtra {
		for _, r := range have {
			if !slices.Contains(want, r) {
				revoke = append(revoke, r)
			}
		}
	}
	return grant, revoke
}

// ---- Backups ----

// newBackup builds the stored backup from a create request.
func newBackup(n backupName, in *alloydbpb.Backup, cluster *alloydbpb.Cluster, now time.Time, uid string) (*alloydbpb.Backup, error) {
	b := &alloydbpb.Backup{}
	if in != nil {
		b = cloneBackup(in)
	}
	if b.ClusterName == "" {
		return nil, status.Error(codes.InvalidArgument, "cluster_name is required: name the cluster to back up.")
	}
	if b.Type != alloydbpb.Backup_TYPE_UNSPECIFIED && b.Type != alloydbpb.Backup_ON_DEMAND {
		return nil, status.Errorf(codes.InvalidArgument, "gcp-local takes ON_DEMAND backups. Backup type %v isn't supported.", b.Type)
	}
	b.Name, b.Uid = n.String(), uid
	b.Type, b.State, b.Reconciling = alloydbpb.Backup_ON_DEMAND, alloydbpb.Backup_CREATING, false
	b.CreateTime, b.UpdateTime, b.DeleteTime, b.CreateCompletionTime = timestamppb.New(now), timestamppb.New(now), nil, nil
	b.ClusterUid, b.DatabaseVersion = cluster.Uid, cluster.DatabaseVersion
	b.SizeBytes, b.Etag = 0, ""
	b.EncryptionInfo = nil
	return b, nil
}
