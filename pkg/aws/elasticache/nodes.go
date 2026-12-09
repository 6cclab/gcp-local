package elasticache

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/cacheserver"
)

var engineDefaults = map[string]string{"redis": "7.2.0", "valkey": "8.0.0", "memcached": "1.6.22"}

func family(engine, version string) string {
	major, tail, _ := strings.Cut(version, ".")
	minor, _, _ := strings.Cut(tail, ".")
	switch engine {
	case "redis":
		if major >= "6" {
			return engine + major
		}
	case "valkey":
		return engine + major
	}
	return engine + major + "." + minor
}

func (s *Service) prepareCache(sc scope, r *resource) error {
	f := r.Spec
	configureACLPassword(r)
	if r.Kind != "cluster" {
		f.defaults(fields{"Engine": "redis"})
	}
	engine := strings.ToLower(f.str("Engine"))
	if engineDefaults[engine] == "" || (engine == "memcached" && r.Kind != "cluster") {
		return invalid("Invalid engine: %s", engine)
	}
	f["Engine"] = engine
	version := f.str("EngineVersion")
	if version == "" {
		version = engineDefaults[engine]
		if major := f.str("MajorEngineVersion"); major != "" && !strings.HasPrefix(version, major+".") {
			version = major + ".0.0"
		}
	}
	if version == "6.x" && engine == "redis" {
		version = "6.2"
	}
	for strings.Count(version, ".") < 2 {
		version += ".0"
	}
	f["EngineVersion"] = version
	family := family(engine, version)
	if r.Kind == "serverlesscache" {
		major, _, _ := strings.Cut(version, ".")
		f.defaults(fields{"MajorEngineVersion": major})
	}
	port := 6379
	if engine == "memcached" {
		port = 11211
	}
	f.defaults(fields{
		"Port": float64(port), "CacheNodeType": "cache.t3.micro", "CacheParameterGroupName": "default." + family,
		"AutoMinorVersionUpgrade": true, "SnapshotRetentionLimit": float64(0), "TransitEncryptionEnabled": false,
		"AtRestEncryptionEnabled": false, "PreferredMaintenanceWindow": "sun:05:00-sun:06:00",
		"SnapshotWindow": "03:00-04:00", "PreferredAvailabilityZone": sc.region + "a", "NetworkType": "ipv4", "IpDiscovery": "ipv4",
	})
	if f.num("Port") < 1 || f.num("Port") > 65535 {
		return invalid("Invalid port: %d", f.num("Port"))
	}
	if r.Kind == "cluster" {
		f.defaults(fields{"NumCacheNodes": float64(1)})
		count := f.num("NumCacheNodes")
		if count < 1 || count > 40 || (engine != "memcached" && count != 1) {
			return invalid("Invalid NumCacheNodes for engine %s: %d", engine, count)
		}
	}
	if r.Kind == "replicationgroup" {
		f.defaults(fields{"AutomaticFailoverEnabled": false, "MultiAZEnabled": false})
		if _, ok := f["NumCacheClusters"]; !ok {
			count := 1
			if f.flag("AutomaticFailoverEnabled") {
				count = 2
			}
			f["NumCacheClusters"] = float64(count)
		}
		if !clustered(r) && f.flag("AutomaticFailoverEnabled") && replicas(r) < 1 {
			return invalid("Automatic failover requires at least two cache clusters.")
		}
		if shardCount(r) < 1 || shardCount(r) > 90 || replicas(r) < 0 || replicas(r) > 5 || shardCount(r)*(1+replicas(r)) > 90 {
			return invalid("Invalid number of node groups or replicas.")
		}
	}
	if token := f.str("AuthToken"); token != "" && (engine == "memcached" || len(token) < 16 || len(token) > 128) {
		return invalid("AuthToken must contain between 16 and 128 characters.")
	}
	if name := f.str("CacheParameterGroupName"); !strings.HasPrefix(name, "default.") {
		if _, err := sc.require("parametergroup", name); err != nil {
			return err
		}
	}
	if name := f.str("CacheSubnetGroupName"); name != "" && name != "default" {
		if _, err := sc.require("subnetgroup", name); err != nil {
			return err
		}
	}
	for _, name := range f.list("CacheSecurityGroupNames") {
		if _, err := sc.require("securitygroup", name); err != nil {
			return err
		}
	}
	for _, id := range aclGroups(r) {
		if _, err := sc.require("usergroup", id); err != nil {
			return err
		}
	}
	if r.Job == "" && len(r.Nodes) == 0 {
		if name := strings.ToLower(f.str("SnapshotName")); name != "" {
			f["SnapshotName"] = name
			snapshot, err := sc.require("snapshot", name)
			if err != nil {
				return err
			}
			if snapshot.Status != "available" {
				return invalidState(snapshot)
			}
		}
	}
	if f.flag("TransitEncryptionEnabled") {
		f.defaults(fields{"TransitEncryptionMode": "required"})
	}
	return nil
}

func clustered(r *resource) bool {
	return r.Kind == "replicationgroup" && (r.Spec.str("ClusterMode") == "enabled" || r.Spec.num("NumNodeGroups") > 1 || strings.HasSuffix(r.Spec.str("CacheParameterGroupName"), ".cluster.on"))
}

func shardCount(r *resource) int {
	if _, ok := r.Spec["NumNodeGroups"]; ok {
		return r.Spec.num("NumNodeGroups")
	}
	return 1
}

func replicas(r *resource) int {
	if count, ok := r.Spec["ReplicasPerNodeGroup"]; ok {
		return int(count.(float64))
	}
	return r.Spec.num("NumCacheClusters") - 1
}

func desiredNodes(r *resource) []node {
	var nodes []node
	switch r.Kind {
	case "replicationgroup":
		for shard := range shardCount(r) {
			for i := range replicas(r) + 1 {
				id := fmt.Sprintf("%03d", i+1)
				if clustered(r) {
					id = fmt.Sprintf("%04d-%03d", shard+1, i+1)
				}
				nodes = append(nodes, node{ID: id, Shard: shard, Primary: i == 0})
			}
		}
	case "cluster", "serverlesscache":
		for i := range max(1, r.Spec.num("NumCacheNodes")) {
			nodes = append(nodes, node{ID: fmt.Sprintf("%04d", i+1), Primary: true})
		}
	}
	return nodes
}

func (s *Service) name(sc scope, r *resource) string {
	return "aws-local-ec-" + s.stateKey + "-" + sc.account + "-" + sc.region + "-" + r.Kind + "-" + r.ID
}

func (s *Service) labels() map[string]string {
	return map[string]string{containers.LabelState: s.stateKey, containers.LabelKind: "elasticache"}
}

func (s *Service) dataDir(sc scope, r *resource, n node) string {
	return filepath.Join(s.path(sc, r), n.ID)
}

func (s *Service) command(ctx context.Context, n node, password string, args ...string) (string, error) {
	return s.client.Do(ctx, nodeAddress(n), password, args...)
}

func nodeAddress(n node) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(n.Port))
}

type networkRuntime interface {
	EnsureNetwork(context.Context, string, map[string]string) error
	RemoveNetwork(context.Context, string) error
	ContainerIP(context.Context, string, string) (string, error)
}

func image(r *resource) string {
	version := r.Spec.str("EngineVersion")
	major, rest, _ := strings.Cut(version, ".")
	minor, _, _ := strings.Cut(rest, ".")
	switch r.Spec.str("Engine") {
	case "valkey":
		return "valkey/valkey:" + major + "." + minor
	case "memcached":
		return "memcached:" + major + "." + minor + "-alpine"
	default:
		// ElastiCache labels its Redis OSS release 7.1. The corresponding
		// stable upstream release is 7.2, which Docker publishes.
		if major == "7" && minor == "1" {
			minor = "2"
		}
		return "redis:" + major + "." + minor
	}
}

func internalPort(r *resource, n node) string {
	if clustered(r) {
		return strconv.Itoa(n.Port)
	}
	if r.Spec.str("Engine") == "memcached" {
		return "11211"
	}
	return "6379"
}

func (s *Service) recoverCache(ctx context.Context, sc scope, r *resource) error {
	if len(r.Nodes) == 0 || r.Status != "available" {
		return nil
	}
	for _, n := range r.Nodes {
		if _, err := s.server.Runtime.HostPort(ctx, s.name(sc, r)+"-"+n.ID, internalPort(r, n)); err != nil {
			r.Status, r.Job, r.Due = "modifying", "recover", s.now()
			return sc.save(r)
		}
	}
	return nil
}

func (s *Service) reconcile(ctx context.Context, sc scope, r *resource) error {
	desired := desiredNodes(r)
	old := make(map[string]node, len(r.Nodes))
	for _, n := range r.Nodes {
		old[n.ID] = n
	}
	for i, n := range desired {
		if prev, ok := old[n.ID]; ok {
			desired[i] = prev
		}
	}
	for shard := range shardCount(r) {
		primary := slices.IndexFunc(desired, func(n node) bool { return n.Shard == shard && n.Primary })
		if primary < 0 {
			i := slices.IndexFunc(desired, func(n node) bool { return n.Shard == shard })
			if i >= 0 {
				desired[i].Primary = true
			}
		}
	}
	network := ""
	bridge, _ := s.server.Runtime.(networkRuntime)
	if r.Kind == "replicationgroup" && bridge != nil {
		network = s.name(sc, r)
		if err := bridge.EnsureNetwork(ctx, network, s.labels()); err != nil {
			return err
		}
	}
	password := r.password()
	for i, n := range desired {
		restart := r.Job == "reboot" && (len(r.Spec.list("CacheNodeIdsToReboot")) == 0 || slices.Contains(r.Spec.list("CacheNodeIdsToReboot"), n.ID))
		if n.Port != 0 && !restart {
			if r.Job != "recover" {
				continue
			}
			if _, err := s.server.Runtime.HostPort(ctx, s.name(sc, r)+"-"+n.ID, internalPort(r, n)); err == nil {
				continue
			}
		}
		if restart && r.Spec.str("Engine") != "memcached" {
			if _, err := s.command(ctx, n, password, "SAVE"); err != nil {
				return err
			}
		}
		start, err := s.startNode(ctx, sc, r, n, network)
		if err != nil {
			return err
		}
		desired[i] = start
		if index := slices.IndexFunc(r.Nodes, func(current node) bool { return current.ID == n.ID }); index >= 0 {
			r.Nodes[index] = start
		} else {
			r.Nodes = append(r.Nodes, start)
		}
		if err := sc.save(r); err != nil {
			return err
		}
	}
	if r.Kind == "replicationgroup" {
		if clustered(r) && bridge != nil {
			if err := s.configureCluster(ctx, sc, r, desired, bridge, network); err != nil {
				return err
			}
		} else if err := s.configureReplicas(ctx, sc, r, desired); err != nil {
			return err
		}
	}
	if r.Spec.str("Engine") != "memcached" {
		for _, n := range desired {
			if err := s.applySettings(ctx, sc, r, n); err != nil {
				return err
			}
		}
	}
	for _, n := range r.Nodes {
		if !slices.ContainsFunc(desired, func(want node) bool { return want.ID == n.ID }) {
			if err := s.removeNode(ctx, sc, r, n); err != nil {
				return err
			}
		}
	}
	r.Nodes = desired
	delete(r.Spec, "CacheNodeIdsToReboot")
	return nil
}

func (s *Service) startNode(ctx context.Context, sc scope, r *resource, n node, network string) (node, error) {
	password := r.password()
	cfg := cacheserver.Config{Name: s.name(sc, r) + "-" + n.ID, Engine: r.Spec.str("Engine"), Image: image(r), Network: network, Labels: s.labels(), Password: password, DataDir: s.dataDir(sc, r, n)}
	if n.Port != 0 {
		cfg.HostPort = strconv.Itoa(n.Port)
	} else {
		cfg.HostPort = strconv.Itoa(r.Spec.num("Port"))
	}
	if r.Kind == "replicationgroup" {
		cfg.Args = append(cfg.Args, "--repl-diskless-sync-delay", "0")
		if password != "" {
			cfg.Args = append(cfg.Args, "--masterauth", password)
		}
	}
	if clustered(r) && network != "" {
		if n.Port == 0 {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return n, err
			}
			n.Port = listener.Addr().(*net.TCPAddr).Port
			listener.Close()
		}
		cfg.Port = strconv.Itoa(n.Port)
		cfg.HostPort, cfg.StrictPort = cfg.Port, true
		cfg.Args = append(cfg.Args, "--port", cfg.Port, "--cluster-enabled", "yes", "--cluster-port", "16379",
			"--cluster-announce-hostname", "localhost", "--cluster-preferred-endpoint-type", "hostname", "--cluster-require-full-coverage", "no")
	}
	if name := r.Spec.str("SnapshotName"); name != "" && r.Job == "create" && n.Primary {
		snapshot := &resource{Kind: "snapshot", ID: name}
		if err := copyFile(filepath.Join(s.path(sc, snapshot), dumpName(n.Shard)), filepath.Join(cfg.DataDir, "dump.rdb")); err != nil {
			return n, err
		}
	}
	addr, err := s.server.Start(ctx, cfg)
	if err != nil {
		if s.server.Runtime != nil {
			s.server.Runtime.Stop(ctx, cfg.Name)
		}
		return n, err
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return n, err
	}
	n.Port, err = strconv.Atoi(port)
	return n, err
}

func (s *Service) configureReplicas(ctx context.Context, sc scope, r *resource, nodes []node) error {
	password := r.password()
	for _, primary := range nodes {
		if !primary.Primary {
			continue
		}
		if _, err := s.command(ctx, primary, password, "REPLICAOF", "NO", "ONE"); err != nil {
			return err
		}
		host := s.name(sc, r) + "-" + primary.ID
		if bridge, ok := s.server.Runtime.(networkRuntime); ok {
			var err error
			host, err = bridge.ContainerIP(ctx, host, s.name(sc, r))
			if err != nil {
				return err
			}
		}
		for _, replica := range nodes {
			if replica.Primary || replica.Shard != primary.Shard {
				continue
			}
			if _, err := s.command(ctx, replica, password, "CONFIG", "SET", "masterauth", password); err != nil {
				return err
			}
			if _, err := s.command(ctx, replica, password, "REPLICAOF", host, "6379"); err != nil {
				return err
			}
			if err := s.waitFor(ctx, replica, password, func(info string) bool { return strings.Contains(info, "master_link_status:up") }, "INFO", "replication"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) removeNode(ctx context.Context, sc scope, r *resource, n node) error {
	return s.server.Remove(ctx, s.name(sc, r)+"-"+n.ID, s.dataDir(sc, r, n))
}

func (s *Service) removeNodes(ctx context.Context, sc scope, r *resource) error {
	for _, n := range r.Nodes {
		if err := s.removeNode(ctx, sc, r, n); err != nil {
			return err
		}
	}
	if r.Kind == "replicationgroup" {
		if bridge, ok := s.server.Runtime.(networkRuntime); ok {
			if err := bridge.RemoveNetwork(ctx, s.name(sc, r)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) discard(ctx context.Context, sc scope, r *resource) error {
	if isCache(r.Kind) {
		if err := s.removeNodes(ctx, sc, r); err != nil {
			return err
		}
	}
	if isCache(r.Kind) || r.Kind == "snapshot" {
		return os.RemoveAll(s.path(sc, r))
	}
	return nil
}

func (s *Service) changeTopology(sc scope, action string, in fields) (fields, error) {
	kind := "replicationgroup"
	if action == "RebootCacheCluster" {
		kind = "cluster"
	}
	r, err := sc.require(kind, strings.ToLower(in.str(kinds[kind].id)))
	if err != nil {
		return nil, err
	}
	if r.Status != "available" {
		return nil, invalidState(r)
	}
	switch action {
	case "RebootCacheCluster":
		ids := in.list("CacheNodeIdsToReboot")
		for _, id := range ids {
			if !slices.ContainsFunc(r.Nodes, func(n node) bool { return n.ID == id }) {
				return nil, invalid("Invalid cache node ID: %s", id)
			}
		}
		r.Spec["CacheNodeIdsToReboot"] = ids
		s.schedule(r, "rebooting cluster nodes", "reboot")
	case "TestFailover":
		shard, err := strconv.Atoi(in.str("NodeGroupId"))
		if err != nil || shard < 1 || shard > shardCount(r) {
			return nil, invalid("Invalid NodeGroupId: %s", in.str("NodeGroupId"))
		}
		if !r.Spec.flag("AutomaticFailoverEnabled") {
			return nil, invalid("Automatic failover is not enabled for this replication group.")
		}
		primary := slices.IndexFunc(r.Nodes, func(n node) bool { return n.Shard == shard-1 && n.Primary })
		replica := slices.IndexFunc(r.Nodes, func(n node) bool { return n.Shard == shard-1 && !n.Primary })
		if primary < 0 || replica < 0 {
			return nil, invalid("No replica available for failover.")
		}
		r.Spec["FailoverNode"] = r.Nodes[replica].ID
		s.schedule(r, "modifying", "failover")
	default:
		count := in.num("NewReplicaCount")
		if _, ok := in["NewReplicaCount"]; !ok || count < 0 || count > 5 {
			return nil, invalid("Invalid NewReplicaCount.")
		}
		if clustered(r) {
			return nil, invalid("Changing replica counts on cluster mode groups is unsupported.")
		}
		r.Spec["ReplicasPerNodeGroup"], r.Spec["NumCacheClusters"] = float64(count), float64(count+1)
		s.schedule(r, "modifying", "modify")
	}
	if err := sc.save(r); err != nil {
		return nil, err
	}
	return s.wrapped(sc, r, in), nil
}
