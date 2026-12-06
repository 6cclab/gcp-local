package elasticache

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func slotRange(shard, count int) (int, int) {
	return shard * 16384 / count, (shard+1)*16384/count - 1
}

func (s *Service) configureCluster(ctx context.Context, sc scope, r *resource, nodes []node, bridge networkRuntime, network string) error {
	password := r.password()
	identities := make(map[string]string, len(nodes))
	for _, n := range nodes {
		id, err := s.command(ctx, n, password, "CLUSTER", "MYID")
		if err != nil {
			return err
		}
		identities[n.ID] = id
	}
	seed := nodes[0]
	for _, n := range nodes[1:] {
		ip, err := bridge.ContainerIP(ctx, s.name(sc, r)+"-"+n.ID, network)
		if err != nil {
			return err
		}
		if _, err := s.command(ctx, seed, password, "CLUSTER", "MEET", ip, strconv.Itoa(n.Port), "16379"); err != nil {
			return err
		}
	}
	for _, n := range nodes {
		if !n.Primary {
			continue
		}
		start, end := slotRange(n.Shard, shardCount(r))
		if _, err := s.command(ctx, n, password, "CLUSTER", "ADDSLOTSRANGE", strconv.Itoa(start), strconv.Itoa(end)); err != nil && !strings.Contains(err.Error(), "already busy") {
			return err
		}
	}
	for _, n := range nodes {
		if err := s.waitFor(ctx, n, password, func(info string) bool {
			return strings.Contains(info, fmt.Sprintf("cluster_known_nodes:%d\r\n", len(nodes))) && strings.Contains(info, "cluster_state:ok")
		}, "CLUSTER", "INFO"); err != nil {
			return err
		}
	}
	for _, n := range nodes {
		if n.Primary {
			continue
		}
		for _, primary := range nodes {
			if !primary.Primary || primary.Shard != n.Shard {
				continue
			}
			if _, err := s.command(ctx, n, password, "CLUSTER", "REPLICATE", identities[primary.ID]); err != nil {
				return err
			}
			if err := s.waitFor(ctx, n, password, func(info string) bool { return strings.Contains(info, "master_link_status:up") }, "INFO", "replication"); err != nil {
				return err
			}
		}
	}
	// Nodes learn each other's announced hostname by gossip. Until a node has,
	// its MOVED redirects name the target "?".
	for _, n := range nodes {
		if err := s.waitFor(ctx, n, password, func(out string) bool { return knowsHostnames(out, len(nodes)) }, "CLUSTER", "NODES"); err != nil {
			return err
		}
	}
	return nil
}

// knowsHostnames reports whether CLUSTER NODES lists count nodes, each with
// its announced hostname. The address field reads ip:port@cport,hostname,
// and Redis 7.2 adds auxiliary fields after the hostname.
func knowsHostnames(clusterNodes string, count int) bool {
	seen := 0
	for _, line := range strings.Split(strings.TrimSpace(clusterNodes), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		_, extra, _ := strings.Cut(fields[1], ",")
		if hostname, _, _ := strings.Cut(extra, ","); hostname == "" {
			return false
		}
		seen++
	}
	return seen == count
}

func (s *Service) failover(ctx context.Context, sc scope, r *resource) error {
	target := r.Spec.str("FailoverNode")
	password := r.password()
	for i, n := range r.Nodes {
		if n.ID != target {
			continue
		}
		if clustered(r) {
			if _, err := s.command(ctx, n, password, "CLUSTER", "FAILOVER"); err != nil {
				return err
			}
			if err := s.waitFor(ctx, n, password, func(info string) bool { return strings.Contains(info, "role:master") }, "INFO", "replication"); err != nil {
				return err
			}
		} else {
			if err := s.waitFor(ctx, n, password, func(info string) bool { return strings.Contains(info, "master_link_status:up") }, "INFO", "replication"); err != nil {
				return err
			}
		}
		for j := range r.Nodes {
			if r.Nodes[j].Shard == n.Shard {
				r.Nodes[j].Primary = i == j
			}
		}
		delete(r.Spec, "FailoverNode")
		if clustered(r) {
			return nil
		}
		return s.configureReplicas(ctx, sc, r, r.Nodes)
	}
	return fmt.Errorf("replica %s is unavailable", target)
}

func (s *Service) waitFor(ctx context.Context, n node, password string, ready func(string) bool, args ...string) error {
	// Injected clients report successful commands without a live Redis server.
	if s.server.Client != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		response, err := s.command(ctx, n, password, args...)
		if err == nil && ready(response) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("cache node %s did not become ready for %s: %w (%s, %v)", n.ID, strings.Join(args, " "), ctx.Err(), response, err)
		case <-tick.C:
		}
	}
}
