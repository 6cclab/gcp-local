package run

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/6cclab/stackyard/pkg/containers"
)

func ingressIndex(cs []*runpb.Container) int {
	for i, c := range cs {
		if len(c.Ports) > 0 {
			return i
		}
	}
	return 0
}

func startOrder(cs []*runpb.Container) ([]int, error) {
	names := map[string]int{}
	for i, c := range cs {
		if c.Name == "" {
			continue
		}
		if _, ok := names[c.Name]; ok {
			return nil, status.Errorf(codes.InvalidArgument, "Duplicate container name %q.", c.Name)
		}
		names[c.Name] = i
	}
	var order []int
	for len(order) < len(cs) {
		before := len(order)
		for i, c := range cs {
			if slices.Contains(order, i) {
				continue
			}
			ready := true
			for _, name := range c.DependsOn {
				idx, exists := names[name]
				if !exists {
					return nil, status.Errorf(codes.InvalidArgument, "Container %q depends on unknown container %q.", c.Name, name)
				}
				ready = ready && slices.Contains(order, idx)
			}
			if ready {
				order = append(order, i)
			}
		}
		if before == len(order) {
			return nil, status.Error(codes.InvalidArgument, "Container dependencies contain a cycle.")
		}
	}
	return order, nil
}

func (s *Service) instanceRequest(n serviceName, svc *runpb.Service, revision string) containers.Request {
	r := containers.Request{
		Label: "Service " + n.ID, Version: revision,
		Timeout:        svc.Template.GetTimeout().AsDuration(),
		StartupTimeout: startupWindow(svc.Template.Containers),
		Concurrency:    int(svc.Template.MaxInstanceRequestConcurrency),
		MaxInstances:   int(svc.Template.GetScaling().GetMaxInstanceCount()),
		MinInstances:   int(svc.Template.GetScaling().GetMinInstanceCount()),
	}
	r.Start = func(ctx context.Context) (string, func(context.Context), error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(s.ctx, cancel)
		defer stop()
		return s.startInstance(ctx, n, svc, revision, r)
	}
	return r
}

func (s *Service) startInstance(ctx context.Context, n serviceName, svc *runpb.Service, rev string, request containers.Request) (addr string, stop func(context.Context), err error) {
	labels := s.containerLabels()
	labels["gcp-local.service"] = n.String()
	labels["gcp-local.revision"] = rev
	name := "gcp-local-run-" + s.stateKey + "-" + n.ID + "-" + randomUUID()
	group := containerGroup{
		containers: svc.Template.Containers, volumes: svc.Template.Volumes,
		port: containerPort(svc), foreground: -1,
		spec: func(ctx context.Context, i int) (containers.Container, error) {
			return s.container(ctx, n, svc, rev, i)
		},
		restart: func(addr string) { s.pool.Restart(s.ctx, rev, addr, request) },
	}
	return s.startGroup(ctx, n, name, labels, group)
}

type containerGroup struct {
	containers []*runpb.Container
	volumes    []*runpb.Volume
	port       string
	foreground int
	run        func(context.Context, containers.Container) error
	spec       func(context.Context, int) (containers.Container, error)
	restart    func(string)
	started    func(string)
}

func (s *Service) startGroup(ctx context.Context, n serviceName, name string, labels map[string]string, group containerGroup) (addr string, stop func(context.Context), err error) {
	cs := group.containers
	order, err := startOrder(cs)
	if err != nil {
		return "", nil, err
	}
	if group.foreground >= 0 {
		order = append(slices.DeleteFunc(order, func(i int) bool { return i == group.foreground }), group.foreground)
	}
	var names []string
	var cleanups []func(context.Context)
	healthCtx, cancel := context.WithCancel(s.ctx)
	var once sync.Once
	cleanup := func(ctx context.Context) {
		once.Do(func() {
			cancel()
			for i := len(names) - 1; i >= 0; i-- {
				s.opts.Runtime.Stop(ctx, names[i])
			}
			for _, f := range cleanups {
				f(ctx)
			}
		})
	}
	defer func() {
		if err != nil {
			cleanup(context.WithoutCancel(ctx))
		}
	}()

	mounts, err := s.prepareVolumes(ctx, n, name, group.volumes, labels, &cleanups)
	if err != nil {
		return "", nil, err
	}
	port := group.port
	ingress := ingressIndex(cs)
	namespace := ""
	if len(cs) > 1 {
		namespace = name + "-network"
		if err := s.opts.Runtime.Pull(ctx, "rancher/mirrored-pause:3.10.2", &bytes.Buffer{}); err != nil {
			return "", nil, err
		}
		names = append(names, namespace)
		if group.started != nil {
			group.started(namespace)
		}
		addr, err = s.opts.Runtime.Start(ctx, containers.Container{
			Name: namespace, Image: "rancher/mirrored-pause:3.10.2", Port: port,
			ExtraPorts: extraProbePorts(cs, port), Labels: labels, Unpublished: port == "",
		})
		if err != nil {
			return "", nil, err
		}
	}

	type healthCheck struct {
		probe *runpb.Probe
		addr  string
	}
	var liveness []healthCheck
	for _, i := range order {
		c := cs[i]
		spec, err := group.spec(ctx, i)
		if err != nil {
			return "", nil, err
		}
		spec.Name, spec.Labels = fmt.Sprintf("%s-%d", name, i), maps.Clone(labels)
		spec.Unpublished = port == ""
		spec.Mounts = make(map[string]string)
		for _, m := range c.VolumeMounts {
			vol := mounts[m.Name]
			source := vol.source
			if m.SubPath != "" {
				if !filepath.IsLocal(m.SubPath) || !filepath.IsAbs(source) {
					return "", nil, fmt.Errorf("invalid or unsupported sub_path in volume %q", m.Name)
				}
				source = filepath.Join(source, m.SubPath)
			}
			spec.Mounts[source] = m.MountPath + vol.options
		}
		host := namespace
		if namespace != "" {
			spec.Network, spec.Unpublished = "container:"+namespace, true
		} else {
			host = spec.Name
			spec.ExtraPorts = extraProbePorts(cs, port)
		}
		if i == group.foreground {
			return "", cleanup, group.run(ctx, spec)
		}
		names = append(names, spec.Name)
		if group.started != nil {
			group.started(spec.Name)
		}
		appAddr, err := s.opts.Runtime.Start(ctx, spec)
		if err != nil {
			return "", nil, err
		}
		if i == ingress && namespace == "" {
			addr = appAddr
		}
		for _, probe := range []*runpb.Probe{c.StartupProbe, c.LivenessProbe} {
			if probe == nil {
				continue
			}
			probeAddr := appAddr
			if !spec.Unpublished || probeAddr == "" {
				var err error
				probeAddr, err = s.opts.Runtime.HostPort(ctx, host, probePort(probe, port))
				if err != nil {
					return "", nil, err
				}
			}
			if probe == c.StartupProbe {
				if err := s.startup(ctx, probeAddr, probe); err != nil {
					return "", nil, fmt.Errorf("container %q failed its startup probe: %w", c.Name, err)
				}
			} else {
				liveness = append(liveness, healthCheck{probe, probeAddr})
			}
		}
	}
	for _, check := range liveness {
		if group.restart == nil {
			break
		}
		go s.watchLiveness(healthCtx, check.addr, check.probe, func() {
			group.restart(addr)
		})
	}
	return addr, cleanup, nil
}

type volumeMount struct{ source, options string }

type memoryVolumes interface {
	CreateMemoryVolume(context.Context, string, string, map[string]string) error
	RemoveVolume(context.Context, string) error
}

func (s *Service) prepareVolumes(ctx context.Context, n serviceName, instance string, vols []*runpb.Volume, labels map[string]string, cleanup *[]func(context.Context)) (map[string]volumeMount, error) {
	out := make(map[string]volumeMount)
	for _, vol := range vols {
		var mount volumeMount
		switch {
		case vol.GetCloudSqlInstance() != nil:
			mount.source = containers.CloudSQLVolume(s.stateKey)
		case vol.GetNfs() != nil:
			return nil, fmt.Errorf("NFS volume %q cannot be mounted by gcp-local", vol.Name)
		case vol.GetGcs() != nil:
			if s.opts.BucketDirectory == nil {
				return nil, fmt.Errorf("Cloud Storage isn't configured for volume %q", vol.Name)
			}
			path, err := s.opts.BucketDirectory(vol.GetGcs().Bucket)
			if err != nil {
				return nil, err
			}
			mount.source = path
			if vol.GetGcs().ReadOnly {
				mount.options = ":ro"
			}
		case vol.GetEmptyDir() != nil:
			mount.source = instance + "-" + vol.Name
			size, err := tmpfsSize(vol.GetEmptyDir().SizeLimit)
			if err != nil {
				return nil, err
			}
			if runtime, ok := s.opts.Runtime.(memoryVolumes); ok {
				if err := runtime.CreateMemoryVolume(ctx, mount.source, size, labels); err != nil {
					return nil, err
				}
				volume := mount.source
				*cleanup = append(*cleanup, func(ctx context.Context) { runtime.RemoveVolume(ctx, volume) })
			}
		case vol.GetSecret() != nil:
			root, err := os.MkdirTemp(s.stateDir, "run-secret-")
			if err != nil {
				return nil, err
			}
			*cleanup = append(*cleanup, func(context.Context) { os.RemoveAll(root) })
			if err := s.writeSecretVolume(ctx, n.Project, root, vol.GetSecret()); err != nil {
				return nil, err
			}
			mount = volumeMount{root, ":ro"}
		}
		out[vol.Name] = mount
	}
	return out, nil
}

func tmpfsSize(size string) (string, error) {
	if size == "" {
		return "", nil
	}
	for _, unit := range []string{"Ki", "Mi", "Gi", "Ti", "K", "M", "G", "T", ""} {
		value, ok := strings.CutSuffix(size, unit)
		if !ok {
			continue
		}
		if n, err := strconv.ParseUint(value, 10, 64); err == nil && n > 0 {
			return value + strings.ToLower(strings.TrimSuffix(unit, "i")), nil
		}
	}
	return "", fmt.Errorf("invalid emptyDir sizeLimit %q", size)
}

func (s *Service) writeSecretVolume(ctx context.Context, project, root string, vol *runpb.SecretVolumeSource) error {
	if err := os.Chmod(root, 0755); err != nil {
		return err
	}
	items := vol.Items
	if len(items) == 0 {
		items = []*runpb.VersionToPath{{Version: "latest", Path: shortRevision(vol.Secret)}}
	}
	for _, item := range items {
		if !filepath.IsLocal(item.Path) || item.Path == "." || strings.Contains(item.Path, ":") {
			return fmt.Errorf("invalid secret volume item path %q", item.Path)
		}
		data, err := s.readSecret(ctx, project, vol.Secret, item.Version)
		if err != nil {
			return err
		}
		path := filepath.Join(root, item.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		mode := item.Mode
		if mode == 0 {
			mode = vol.DefaultMode
		}
		if mode == 0 {
			mode = 0444
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			return err
		}
		if err := os.Chmod(path, os.FileMode(mode)&0777); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) prepareRevision(n serviceName, svc *runpb.Service, revision string) error {
	for _, vol := range svc.Template.Volumes {
		if vol.GetNfs() != nil {
			return fmt.Errorf("NFS volume %q cannot be mounted by gcp-local", vol.Name)
		}
	}
	req := s.instanceRequest(n, svc, revision)
	warm := req
	for _, c := range svc.Template.Containers {
		if err := s.pull(c.Image); err != nil {
			return err
		}
		if c.StartupProbe != nil {
			warm.MinInstances = max(1, warm.MinInstances)
		}
	}
	if warm.MinInstances == 0 {
		return nil
	}
	if err := s.pool.Warm(s.ctx, revision, warm); err != nil {
		return err
	}
	s.pool.SetMinimum(revision, req.MinInstances)
	return nil
}

// Tick removes idle instances using the pool's clock.
func (s *Service) Tick(ctx context.Context) {
	if s.opts.Runtime == nil {
		return
	}
	s.pool.Sweep(ctx)
	s.tickWorkers(ctx)
	for _, warm := range s.warmRevisions() {
		s.pool.Warm(ctx, warm.Version, warm)
	}
}

// warmRevisions reads persisted minimums so a restarted stack restores them.
func (s *Service) warmRevisions() []containers.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var warm []containers.Request
	for _, db := range s.dbs {
		services, err := s.listLocked(db, "")
		if err != nil {
			continue
		}
		for _, svc := range services {
			n, err := parseServiceName(svc.Name)
			if err != nil {
				continue
			}
			active := map[string]bool{svc.LatestReadyRevision: true}
			for _, target := range svc.TrafficStatuses {
				if target.Percent > 0 || target.Tag != "" {
					active[n.String()+"/revisions/"+shortRevision(target.Revision)] = true
				}
			}
			for name := range active {
				if name == "" {
					continue
				}
				rev, err := revisionLocked(db, name)
				if err != nil || rev.Scaling.GetMinInstanceCount() <= 0 {
					continue
				}
				warm = append(warm, s.instanceRequest(n, revisionTemplate(rev), name))
			}
		}
	}
	return warm
}

func revisionTemplate(rev *runpb.Revision) *runpb.Service {
	return &runpb.Service{Template: &runpb.RevisionTemplate{
		Containers: rev.Containers, Volumes: rev.Volumes, Timeout: rev.Timeout,
		Scaling: rev.Scaling, MaxInstanceRequestConcurrency: rev.MaxInstanceRequestConcurrency,
	}}
}
