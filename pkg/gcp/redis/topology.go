package redis

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/redis/apiv1/redispb"

	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/containers/cacheserver"
)

// endpoint forwards each connection to one node. Changing targets drops
// existing connections so clients reconnect to the new topology.
type endpoint struct {
	net.Listener
	mu      sync.Mutex
	targets []string
	next    int
	conns   map[net.Conn]struct{}
}

func listenEndpoint(port string) (*endpoint, error) {
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return nil, err
	}
	e := &endpoint{Listener: l, conns: make(map[net.Conn]struct{})}
	go e.serve()
	return e, nil
}

func (e *endpoint) serve() {
	for {
		conn, err := e.Accept()
		if err != nil {
			return
		}
		e.mu.Lock()
		if len(e.targets) == 0 {
			conn.Close()
		} else {
			target := e.targets[e.next%len(e.targets)]
			e.next++
			e.conns[conn] = struct{}{}
			go e.forward(conn, target)
		}
		e.mu.Unlock()
	}
}

func (e *endpoint) forward(conn net.Conn, target string) {
	defer func() {
		conn.Close()
		e.mu.Lock()
		delete(e.conns, conn)
		e.mu.Unlock()
	}()
	up, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	go func() {
		io.Copy(up, conn)
		up.Close()
	}()
	io.Copy(conn, up)
}

func (e *endpoint) route(targets ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.targets = targets
	e.next = 0
	for c := range e.conns {
		c.Close()
	}
}

func (e *endpoint) port() int32 {
	return int32(e.Addr().(*net.TCPAddr).Port)
}

func (e *endpoint) close() {
	e.Close()
	e.route()
}

type topology struct {
	write, read *endpoint
	addrs       map[string]string
}

type dockerNetwork interface {
	EnsureNetwork(context.Context, string, map[string]string) error
	RemoveNetwork(context.Context, string) error
}

func (s *Service) nodeName(n instanceName, id string) string {
	if id == "node-0" {
		return s.containerName(n)
	}
	return s.containerName(n) + "-" + id
}

func (s *Service) nodeDir(n instanceName, id string) string {
	if id == "node-0" {
		return s.dataDir(n)
	}
	return filepath.Join(s.dataDir(n), id)
}

func (s *Service) primaryDir(n instanceName, inst *redispb.Instance) string {
	return s.nodeDir(n, inst.Nodes[0].Id)
}

func (s *Service) stopNodes(ctx context.Context, n instanceName) error {
	if s.opts.Runtime == nil {
		return nil
	}
	for i := 0; i <= 5; i++ {
		if err := s.opts.Runtime.Stop(ctx, s.nodeName(n, "node-"+strconv.Itoa(i))); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) launchNode(ctx context.Context, n instanceName, inst *redispb.Instance, auth, id, hostPort, network string) (string, error) {
	cfg := cacheserver.Config{
		Name: s.nodeName(n, id), Image: imageFor(inst.RedisVersion), DataDir: s.nodeDir(n, id),
		HostPort: hostPort, Password: auth, Labels: s.containerLabels(), Network: network,
		StrictPort: inst.Port != 0 && hostPort != "",
	}
	if auth != "" && inst.Tier == redispb.Instance_STANDARD_HA {
		cfg.Args = append(cfg.Args, "--masterauth", auth)
	}
	if usesTLS(inst) {
		cfg.Mounts = map[string]string{filepath.Join(s.dataDir(n), "tls"): "/tls"}
		cfg.Args = append(cfg.Args, "--port", "0", "--tls-port", redisPort, "--tls-cert-file", "/tls/server.pem",
			"--tls-key-file", "/tls/server.key", "--tls-ca-cert-file", "/tls/ca.pem", "--tls-auth-clients", "no",
			"--tls-replication", "yes", "--tls-protocols", "TLSv1.2 TLSv1.3")
	}
	server := s.cacheServer()
	server.Client = s.client(inst)
	addr, err := server.Start(ctx, cfg)
	if err != nil {
		return "", err
	}
	for _, cmd := range configCommands(nil, inst) {
		if _, err := server.Client.Do(ctx, addr, auth, cmd...); err != nil {
			return "", fmt.Errorf("the server refused %s %s: %w", cmd[0]+" "+cmd[1], cmd[2], err)
		}
	}
	return addr, nil
}

func (s *Service) getTopology(n instanceName) *topology {
	s.topologiesMu.Lock()
	defer s.topologiesMu.Unlock()
	return s.topologies[n]
}

func (s *Service) launchHA(ctx context.Context, n instanceName, inst *redispb.Instance, auth string) (string, error) {
	top := s.getTopology(n)
	if top == nil {
		port := "0"
		if inst.Port != 0 {
			port = strconv.Itoa(int(inst.Port))
		}
		write, err := listenEndpoint(port)
		if err != nil {
			return "", err
		}
		top = &topology{write: write}
		s.topologiesMu.Lock()
		s.topologies[n] = top
		s.topologiesMu.Unlock()
	}
	top.write.route()
	if top.read != nil {
		top.read.route()
	}
	if err := s.stopNodes(ctx, n); err != nil {
		return "", err
	}
	var network string
	if rt, ok := s.opts.Runtime.(dockerNetwork); ok {
		network = s.containerName(n)
		if err := rt.EnsureNetwork(ctx, network, s.containerLabels()); err != nil {
			return "", err
		}
	}
	top.addrs = make(map[string]string)
	for _, node := range inst.Nodes {
		addr, err := s.launchNode(ctx, n, inst, auth, node.Id, "", network)
		if err != nil {
			return "", err
		}
		top.addrs[node.Id] = addr
		if node != inst.Nodes[0] {
			if err := s.follow(ctx, n, inst, auth, addr, inst.Nodes[0].Id); err != nil {
				return "", err
			}
		}
	}
	// A launched instance is ready once the replicas have loaded the dataset.
	if _, real := s.opts.Runtime.(dockerNetwork); real {
		for _, node := range inst.Nodes[1:] {
			if err := s.waitReplica(ctx, inst, auth, top.addrs[node.Id]); err != nil {
				return "", err
			}
		}
	}
	if err := top.route(inst); err != nil {
		return "", err
	}
	return top.write.Addr().String(), nil
}

func (t *topology) route(inst *redispb.Instance) error {
	if inst.ReadReplicasMode == redispb.Instance_READ_REPLICAS_ENABLED {
		if t.read == nil {
			port := "0"
			if inst.ReadEndpointPort != 0 {
				port = strconv.Itoa(int(inst.ReadEndpointPort))
			}
			read, err := listenEndpoint(port)
			if err != nil {
				return err
			}
			t.read = read
		}
		var readers []string
		for _, node := range inst.Nodes[1:] {
			if addr := t.addrs[node.Id]; addr != "" {
				readers = append(readers, addr)
			}
		}
		t.read.route(readers...)
		inst.ReadEndpoint, inst.ReadEndpointPort = containers.HostName, t.read.port()
	} else {
		if t.read != nil {
			t.read.close()
			t.read = nil
		}
		inst.ReadEndpoint, inst.ReadEndpointPort = "", 0
	}
	t.write.route(t.addrs[inst.Nodes[0].Id])
	return nil
}

func (s *Service) follow(ctx context.Context, n instanceName, inst *redispb.Instance, auth, addr, leader string) error {
	command := "REPLICAOF"
	if versionIndex(inst.RedisVersion) < versionIndex("REDIS_5_0") {
		command = "SLAVEOF"
	}
	host, port := "NO", "ONE"
	if leader != "" {
		host, port = s.nodeName(n, leader), redisPort
	}
	_, err := s.client(inst).Do(ctx, addr, auth, command, host, port)
	return err
}

func infoValues(info string) map[string]string {
	values := make(map[string]string)
	for _, line := range strings.Split(info, "\r\n") {
		if key, value, ok := strings.Cut(line, ":"); ok {
			values[key] = value
		}
	}
	return values
}

func (s *Service) waitReplica(ctx context.Context, inst *redispb.Instance, auth, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, s.opts.ReadyTimeout)
	defer cancel()
	ticker := time.NewTicker(s.opts.PollInterval)
	defer ticker.Stop()
	for {
		info, err := s.client(inst).Do(ctx, addr, auth, "INFO", "replication")
		if err == nil && infoValues(info)["master_link_status"] == "up" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("replica did not synchronize: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (s *Service) closeEndpoints(n instanceName) {
	s.topologiesMu.Lock()
	defer s.topologiesMu.Unlock()
	if top := s.topologies[n]; top != nil {
		top.write.close()
		if top.read != nil {
			top.read.close()
		}
		delete(s.topologies, n)
	}
}

func (s *Service) applyUpdate(n instanceName, cur, upd *redispb.Instance, auth, newAuth string) error {
	top := s.getTopology(n)
	if top != nil && (auth != newAuth || cur.ReplicaCount != upd.ReplicaCount) {
		if _, err := s.client(cur).Do(s.ctx, serverAddr(cur), auth, "SAVE"); err != nil {
			return err
		}
		if _, err := s.launch(s.ctx, n, upd, newAuth); err != nil {
			if _, back := s.launch(s.ctx, n, cur, auth); back != nil {
				cur.State, cur.StatusMessage = redispb.Instance_REPAIRING, back.Error()
			}
			return err
		}
		return nil
	}
	addrs := []string{serverAddr(cur)}
	if top != nil {
		for _, node := range cur.Nodes[1:] {
			addrs = append(addrs, top.addrs[node.Id])
		}
	}
	for _, addr := range addrs {
		for _, cmd := range configCommands(cur, upd) {
			if _, err := s.client(cur).Do(s.ctx, addr, auth, cmd...); err != nil {
				return err
			}
		}
	}
	if newAuth != auth {
		if _, err := s.client(cur).Do(s.ctx, addrs[0], auth, "CONFIG", "SET", "requirepass", newAuth); err != nil {
			return err
		}
	}
	if top != nil && cur.ReadReplicasMode != upd.ReadReplicasMode {
		return top.route(upd)
	}
	return nil
}
