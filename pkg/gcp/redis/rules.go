package redis

// The rules Memorystore applies to instances, as pure functions.

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/redis/apiv1/redispb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
)

var (
	locationPattern = regexp.MustCompile(`^[a-z]+(-[a-z]+)*[0-9]+$`)
	instanceIDRule  = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`)
	eventsPattern   = regexp.MustCompile(`^[KEg$lshzxetmdA]*$`)
)

// instanceName is projects/{project}/locations/{location}/instances/{id}.
type instanceName struct{ Project, Location, ID string }

func (n instanceName) String() string {
	return "projects/" + n.Project + "/locations/" + n.Location + "/instances/" + n.ID
}

func parseLocation(parent string) (project, location string, err error) {
	p := strings.Split(parent, "/")
	if len(p) != 4 || p[0] != "projects" || p[2] != "locations" || gcplocal.ValidateProjectID(p[1]) != nil || (p[3] != "-" && !locationPattern.MatchString(p[3])) {
		return "", "", status.Errorf(codes.InvalidArgument, "Invalid parent %q: use projects/PROJECT_ID/locations/REGION.", parent)
	}
	return p[1], p[3], nil
}

func parseInstanceName(name string) (instanceName, error) {
	p := strings.Split(name, "/")
	if len(p) != 6 || p[4] != "instances" {
		return instanceName{}, status.Errorf(codes.InvalidArgument, "Invalid instance name %q: use projects/PROJECT_ID/locations/REGION/instances/INSTANCE_ID.", name)
	}
	project, location, err := parseLocation(strings.Join(p[:4], "/"))
	if err != nil {
		return instanceName{}, err
	}
	if location == "-" {
		return instanceName{}, status.Errorf(codes.InvalidArgument, "Invalid instance name %q: name a region, not -.", name)
	}
	if !instanceIDRule.MatchString(p[5]) {
		return instanceName{}, status.Errorf(codes.InvalidArgument, "Invalid instance ID %q: use 1 to 40 lowercase letters, digits and hyphens, starting with a letter and not ending with a hyphen.", p[5])
	}
	return instanceName{project, location, p[5]}, nil
}

// ---- Versions ----

// versions are the Redis versions Memorystore offers, oldest first, with the
// image tag gcp-local runs for each.
var versions = []struct{ Name, Tag string }{
	{"REDIS_3_2", "3.2"}, {"REDIS_4_0", "4.0"}, {"REDIS_5_0", "5.0"}, {"REDIS_6_X", "6.2"}, {"REDIS_7_0", "7.0"}, {"REDIS_7_2", "7.2"},
}

// defaultVersion is what Memorystore runs when redis_version is empty: the
// latest.
const defaultVersion = "REDIS_7_2"

func versionIndex(name string) int {
	return slices.IndexFunc(versions, func(v struct{ Name, Tag string }) bool { return v.Name == name })
}

func versionNames() string {
	var names []string
	for _, v := range versions {
		names = append(names, v.Name)
	}
	return strings.Join(names, ", ")
}

// DefaultImage is the image of the version an instance gets without
// redis_version.
var DefaultImage = imageFor(defaultVersion)

// imageFor is the Docker image for a Redis version.
func imageFor(version string) string {
	if i := versionIndex(version); i >= 0 {
		return "redis:" + versions[i].Tag
	}
	return ""
}

// ---- redis_configs ----

// configDefaults are the values Memorystore's supported settings have when
// they aren't set, so removing one from redis_configs resets it.
var configDefaults = map[string]string{
	"maxmemory-policy":        "volatile-lru",
	"notify-keyspace-events":  "",
	"activedefrag":            "no",
	"lfu-decay-time":          "1",
	"lfu-log-factor":          "10",
	"stream-node-max-bytes":   "4096",
	"stream-node-max-entries": "100",
}

var evictionPolicies = []string{"volatile-lru", "allkeys-lru", "volatile-lfu", "allkeys-lfu", "volatile-random", "allkeys-random", "volatile-ttl", "noeviction"}

// supportedConfigs lists the settings redis_configs accepts.
func supportedConfigs() string {
	keys := []string{"maxmemory-gb"}
	for k := range configDefaults {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

// checkConfigs validates redis_configs against the instance's memory size.
func checkConfigs(configs map[string]string, memoryGB int32) error {
	for k, v := range configs {
		bad := func(want string) error {
			return status.Errorf(codes.InvalidArgument, "Invalid value %q for redis_configs %s: %s.", v, k, want)
		}
		switch k {
		case "maxmemory-policy":
			if !slices.Contains(evictionPolicies, v) {
				return bad("use one of " + strings.Join(evictionPolicies, ", "))
			}
		case "notify-keyspace-events":
			if !eventsPattern.MatchString(v) {
				return bad("use letters from KEg$lshzxetmdA")
			}
		case "activedefrag":
			if v != "yes" && v != "no" {
				return bad("use yes or no")
			}
		case "lfu-decay-time", "lfu-log-factor", "stream-node-max-bytes", "stream-node-max-entries":
			if n, err := strconv.ParseUint(v, 10, 32); err != nil {
				return bad("use a whole number")
			} else if k == "lfu-log-factor" && n > 100 {
				return bad("use a number up to 100")
			}
		case "maxmemory-gb":
			gb, err := strconv.ParseFloat(v, 64)
			if err != nil || gb <= 0 {
				return bad("use a number of gigabytes above 0")
			}
			if gb > float64(memoryGB) {
				return bad(fmt.Sprintf("it can't be above the instance's %d GB", memoryGB))
			}
		default:
			return status.Errorf(codes.InvalidArgument, "Unsupported redis_configs key %q. Memorystore accepts %s.", k, supportedConfigs())
		}
	}
	return nil
}

// configCommands are the CONFIG SET commands that bring a running server
// from old's settings to inst's: old is nil for a server that just started.
// A setting dropped from redis_configs goes back to its default. maxmemory
// is always set, from maxmemory-gb or else the instance's size.
// snapshotPeriod is how often an RDB instance takes a snapshot (24 hours
// unless set).
func snapshotPeriod(p redispb.PersistenceConfig_SnapshotPeriod) time.Duration {
	if d, ok := map[redispb.PersistenceConfig_SnapshotPeriod]time.Duration{
		redispb.PersistenceConfig_ONE_HOUR: time.Hour, redispb.PersistenceConfig_SIX_HOURS: 6 * time.Hour,
		redispb.PersistenceConfig_TWELVE_HOURS: 12 * time.Hour,
	}[p]; ok {
		return d
	}
	return 24 * time.Hour
}

// persists reports whether an instance keeps its data across restarts:
// only with RDB snapshots, as in Memorystore.
func persists(inst *redispb.Instance) bool {
	return inst.GetPersistenceConfig().GetPersistenceMode() == redispb.PersistenceConfig_RDB
}

// saveSetting is Redis's save setting for an instance: a snapshot each
// period once anything has changed, or none when persistence is off.
func saveSetting(inst *redispb.Instance) string {
	if !persists(inst) {
		return ""
	}
	return strconv.Itoa(int(snapshotPeriod(inst.PersistenceConfig.RdbSnapshotPeriod).Seconds())) + " 1"
}

func configCommands(old, inst *redispb.Instance) [][]string {
	var cmds [][]string
	set := func(k, v string) { cmds = append(cmds, []string{"CONFIG", "SET", k, v}) }
	if old == nil || saveSetting(old) != saveSetting(inst) {
		set("save", saveSetting(inst))
	}
	limit := memoryLimit(inst.MemorySizeGb, inst.Tier, inst.RedisConfigs["maxmemory-gb"])
	set("maxmemory", strconv.FormatInt(limit, 10))
	keys := map[string]bool{}
	for k := range inst.RedisConfigs {
		if k != "maxmemory-gb" {
			keys[k] = true
		}
	}
	if old == nil {
		keys["maxmemory-policy"] = true // a version's own default may differ
	}
	for k := range old.GetRedisConfigs() {
		if _, known := configDefaults[k]; known {
			keys[k] = true
		}
	}
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		if v, ok := inst.RedisConfigs[k]; ok {
			set(k, v)
		} else {
			set(k, configDefaults[k])
		}
	}
	return cmds
}

// ---- Instances ----

const (
	minMemoryGB = 1
	maxMemoryGB = 300
)

// zoneIn reports whether zone is a zone of region, such as europe-west1-b.
func zoneIn(region, zone string) bool {
	rest, ok := strings.CutPrefix(zone, region+"-")
	return ok && len(rest) == 1 && rest[0] >= 'a' && rest[0] <= 'z'
}

// prepare validates an instance's settings and fills what Memorystore fills,
// so a re-plan shows no drift. cur is the stored instance on an update (its
// output-only fields are kept) and nil on create.
func prepare(n instanceName, inst *redispb.Instance, cur *redispb.Instance, now time.Time) error {
	if inst.Tier == redispb.Instance_TIER_UNSPECIFIED {
		inst.Tier = redispb.Instance_BASIC
	}
	if inst.Tier != redispb.Instance_BASIC && inst.Tier != redispb.Instance_STANDARD_HA {
		return status.Errorf(codes.InvalidArgument, "Invalid tier %v: use BASIC or STANDARD_HA.", inst.Tier)
	}
	if inst.MemorySizeGb < minMemoryGB || inst.MemorySizeGb > maxMemoryGB {
		return status.Errorf(codes.InvalidArgument, "Invalid memory_size_gb %d: use a size from %d to %d GB.", inst.MemorySizeGb, minMemoryGB, maxMemoryGB)
	}
	if inst.RedisVersion == "" {
		inst.RedisVersion = defaultVersion
	}
	if versionIndex(inst.RedisVersion) < 0 {
		return status.Errorf(codes.InvalidArgument, "Unsupported redis_version %q. Memorystore offers %s.", inst.RedisVersion, versionNames())
	}
	if err := checkConfigs(inst.RedisConfigs, inst.MemorySizeGb); err != nil {
		return err
	}
	switch inst.ConnectMode {
	case redispb.Instance_CONNECT_MODE_UNSPECIFIED:
		inst.ConnectMode = redispb.Instance_DIRECT_PEERING
	case redispb.Instance_DIRECT_PEERING, redispb.Instance_PRIVATE_SERVICE_ACCESS:
	default:
		return status.Errorf(codes.InvalidArgument, "Invalid connect_mode %v.", inst.ConnectMode)
	}
	switch inst.TransitEncryptionMode {
	case redispb.Instance_TRANSIT_ENCRYPTION_MODE_UNSPECIFIED, redispb.Instance_DISABLED:
		inst.TransitEncryptionMode = redispb.Instance_DISABLED
	case redispb.Instance_SERVER_AUTHENTICATION:
		if versionIndex(inst.RedisVersion) < versionIndex("REDIS_6_X") {
			return status.Error(codes.InvalidArgument, "In-transit encryption requires Redis version 6.0 or later.")
		}
	default:
		return status.Error(codes.InvalidArgument, "Invalid transit_encryption_mode.")
	}

	// Replicas.
	switch inst.ReadReplicasMode {
	case redispb.Instance_READ_REPLICAS_MODE_UNSPECIFIED:
		inst.ReadReplicasMode = redispb.Instance_READ_REPLICAS_DISABLED
	case redispb.Instance_READ_REPLICAS_DISABLED, redispb.Instance_READ_REPLICAS_ENABLED:
	default:
		return status.Errorf(codes.InvalidArgument, "Invalid read_replicas_mode %v.", inst.ReadReplicasMode)
	}
	readReplicas := inst.ReadReplicasMode == redispb.Instance_READ_REPLICAS_ENABLED
	switch {
	case inst.Tier == redispb.Instance_BASIC && (readReplicas || inst.ReplicaCount != 0):
		return status.Error(codes.InvalidArgument, "Read replicas need the STANDARD_HA tier.")
	case inst.Tier == redispb.Instance_STANDARD_HA && !readReplicas:
		if inst.ReplicaCount != 0 && inst.ReplicaCount != 1 {
			return status.Error(codes.InvalidArgument, "replica_count other than 1 needs read_replicas_mode READ_REPLICAS_ENABLED.")
		}
		inst.ReplicaCount = 1
	case readReplicas && inst.ReplicaCount == 0:
		inst.ReplicaCount = 2
	}
	if inst.ReplicaCount < 0 || inst.ReplicaCount > 5 {
		return status.Errorf(codes.InvalidArgument, "Invalid replica_count %d: use 1 to 5.", inst.ReplicaCount)
	}

	// Locations.
	if inst.LocationId == "" {
		inst.LocationId = n.Location + "-a"
	}
	if !zoneIn(n.Location, inst.LocationId) {
		return status.Errorf(codes.InvalidArgument, "Invalid location_id %q: use a zone in %s, such as %s-a.", inst.LocationId, n.Location, n.Location)
	}
	switch {
	case inst.Tier == redispb.Instance_BASIC && inst.AlternativeLocationId != "":
		return status.Error(codes.InvalidArgument, "alternative_location_id is only for the STANDARD_HA tier.")
	case inst.Tier == redispb.Instance_STANDARD_HA && inst.AlternativeLocationId == "":
		inst.AlternativeLocationId = n.Location + "-b"
		if inst.LocationId == inst.AlternativeLocationId {
			inst.AlternativeLocationId = n.Location + "-a"
		}
	case inst.AlternativeLocationId != "" && !zoneIn(n.Location, inst.AlternativeLocationId):
		return status.Errorf(codes.InvalidArgument, "Invalid alternative_location_id %q: use a zone in %s.", inst.AlternativeLocationId, n.Location)
	case cur == nil && inst.AlternativeLocationId == inst.LocationId:
		return status.Error(codes.InvalidArgument, "location_id and alternative_location_id must be different zones.")
	}
	if cur == nil {
		inst.CurrentLocationId = inst.LocationId
	}

	// Network.
	if inst.AuthorizedNetwork == "" {
		inst.AuthorizedNetwork = "projects/" + n.Project + "/global/networks/default"
	}
	if inst.ConnectMode == redispb.Instance_DIRECT_PEERING {
		if inst.ReservedIpRange == "" {
			inst.ReservedIpRange = rangeFor(n, readReplicas, 0)
		}
		if readReplicas && inst.SecondaryIpRange == "" {
			inst.SecondaryIpRange = rangeFor(n, true, 1)
		}
	}
	if !readReplicas {
		inst.SecondaryIpRange = ""
	}

	// Persistence.
	if inst.PersistenceConfig == nil {
		inst.PersistenceConfig = &redispb.PersistenceConfig{}
	}
	pc := inst.PersistenceConfig
	switch pc.PersistenceMode {
	case redispb.PersistenceConfig_PERSISTENCE_MODE_UNSPECIFIED, redispb.PersistenceConfig_DISABLED:
		inst.PersistenceConfig = &redispb.PersistenceConfig{PersistenceMode: redispb.PersistenceConfig_DISABLED}
	case redispb.PersistenceConfig_RDB:
		if pc.RdbNextSnapshotTime == nil {
			pc.RdbNextSnapshotTime = timestamppb.New(now.Add(snapshotPeriod(pc.RdbSnapshotPeriod)))
		}
	default:
		return status.Errorf(codes.InvalidArgument, "Invalid persistence_mode %v.", pc.PersistenceMode)
	}

	// Output fields.
	inst.PersistenceIamIdentity = "serviceAccount:service-" + gcplocal.ProjectNumber(n.Project) + "@cloud-redis.iam.gserviceaccount.com"
	inst.Nodes = nodesFor(inst)
	if inst.CreateTime == nil {
		inst.CreateTime = timestamppb.New(now)
	}
	return prepareMaintenance(inst, cur, now)
}

// nodesFor lists an instance's nodes: one for BASIC, a primary and its
// replicas for STANDARD_HA, alternating between the two zones.
func nodesFor(inst *redispb.Instance) []*redispb.NodeInfo {
	count := 1
	if inst.Tier == redispb.Instance_STANDARD_HA {
		count += int(inst.ReplicaCount)
	}
	zones := []string{inst.CurrentLocationId, inst.AlternativeLocationId}
	nodes := inst.Nodes
	if len(nodes) > count {
		return nodes[:count]
	}
	for i := 0; len(nodes) < count; i++ {
		id := "node-" + strconv.Itoa(i)
		if slices.ContainsFunc(nodes, func(n *redispb.NodeInfo) bool { return n.Id == id }) {
			continue
		}
		nodes = append(nodes, &redispb.NodeInfo{Id: id, Zone: zones[len(nodes)%2]})
	}
	return nodes
}

// rangeFor picks a reserved range the way Memorystore does from the
// project's free address space: here, a stable one per instance.
func rangeFor(n instanceName, wide bool, which int) string {
	var h uint32 = 2166136261
	for _, c := range []byte(n.String()) {
		h = (h ^ uint32(c)) * 16777619
	}
	size := 29
	if wide {
		size = 28
	}
	// 10.0.0.0/8 in blocks of 16 addresses; the second range sits next to the first.
	block := (h%(1<<20))&^1 + uint32(which)
	return fmt.Sprintf("10.%d.%d.%d/%d", block>>12&255, block>>4&255, block<<4&255, size)
}

// updatable are the fields UpdateInstance accepts, with the sub-fields of
// persistence_config.
var updatable = []string{"display_name", "labels", "memory_size_gb", "redis_configs", "replica_count", "read_replicas_mode",
	"persistence_config", "auth_enabled", "maintenance_policy"}

func checkMask(paths []string) error {
	for _, p := range paths {
		top, _, _ := strings.Cut(p, ".")
		if !slices.Contains(updatable, top) {
			return status.Errorf(codes.InvalidArgument, "Field %s can't be updated. You can update %s.", p, strings.Join(updatable, ", "))
		}
	}
	return nil
}

// memoryLimit reserves the documented Standard Tier replication buffer.
// An explicit maxmemory-gb can lower the resulting limit.
func memoryLimit(gb int32, tier redispb.Instance_Tier, configured string) int64 {
	capacity := int64(gb) << 30
	if tier == redispb.Instance_STANDARD_HA {
		capacity = capacity * 9 / 10
	}
	if limit, err := strconv.ParseFloat(configured, 64); err == nil && limit > 0 && limit < float64(capacity)/(1<<30) {
		return int64(limit * (1 << 30))
	}
	return capacity
}
