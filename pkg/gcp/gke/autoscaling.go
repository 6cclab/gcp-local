package gke

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	pb "cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/6cclab/stackyard/pkg/containers/k3s"
)

const nodeIdlePeriod = 10 * time.Minute

type PoolActivity struct {
	Pending  bool
	IdleTail bool
}

type nodeActivityReader interface {
	NodePoolActivity(context.Context, string, *pb.Cluster) (map[string]PoolActivity, error)
}

func runtimeCluster(c *clusterState) *pb.Cluster {
	spec := proto.CloneOf(c.Spec)
	for _, pool := range spec.NodePools {
		pool.InitialNodeCount = nodePoolSize(c, pool)
	}
	return spec
}

func (s *Service) autoscale(ctx context.Context, t task, reader nodeActivityReader) error {
	spec := runtimeCluster(t.cluster)
	if !slices.ContainsFunc(spec.NodePools, func(p *pb.NodePool) bool { return p.GetAutoscaling().GetEnabled() }) {
		return nil
	}
	for _, pool := range spec.NodePools {
		pool.InitialNodeCount = min(pool.InitialNodeCount, s.maxNodes)
	}
	activity, err := reader.NodePoolActivity(ctx, t.project, spec)
	if err != nil {
		return err
	}
	now := s.now()
	next := *t.cluster
	next.PoolCounts = maps.Clone(next.PoolCounts)
	next.IdleSince = maps.Clone(next.IdleSince)
	if next.PoolCounts == nil {
		next.PoolCounts = map[string]int32{}
	}
	if next.IdleSince == nil {
		next.IdleSince = map[string]time.Time{}
	}
	var resized, changed, usedPending bool
	for _, pool := range spec.NodePools {
		auto := pool.GetAutoscaling()
		if !auto.GetEnabled() {
			continue
		}
		current := min(pool.InitialNodeCount, s.maxNodes)
		minimum, maximum := auto.GetMinNodeCount(), auto.GetMaxNodeCount()
		if auto.TotalMaxNodeCount != 0 {
			minimum, maximum = auto.TotalMinNodeCount, auto.TotalMaxNodeCount
		} else {
			zones := int32(max(1, len(pool.Locations)))
			minimum, maximum = minimum*zones, maximum*zones
		}
		maximum = min(s.maxNodes, max(0, maximum))
		minimum = min(maximum, max(0, minimum))
		observed := activity[pool.Name]
		desired := min(maximum, max(minimum, current))
		since := next.IdleSince[pool.Name]
		switch {
		case observed.Pending:
			if !usedPending && current < maximum {
				desired = max(desired, current+1)
				usedPending = true
			}
		case observed.IdleTail && desired == current && current > minimum:
			if since.IsZero() {
				next.IdleSince[pool.Name] = now
				changed = true
			} else if now.Sub(since) >= nodeIdlePeriod {
				desired--
			}
		}
		if desired != current {
			next.PoolCounts[pool.Name] = desired
			resized = true
		}
		if !since.IsZero() && (observed.Pending || !observed.IdleTail || desired != current) {
			delete(next.IdleSince, pool.Name)
			changed = true
		}
	}
	if !resized && !changed {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.copyProject(t.project)
	if p.Clusters[t.key] != t.cluster {
		return nil
	}
	if resized {
		next.Spec = proto.CloneOf(t.cluster.Spec)
		next.Spec.Status = pb.Cluster_RECONCILING
		next.PendingSince = now
	}
	p.Clusters[t.key] = &next
	return s.save(t.project, p)
}

func agentName(cluster string, pool *pb.NodePool, index int32) string {
	fingerprint := shortHash(pool.Version + "\x00" + strings.Join(agentArgs(pool), "\x00"))
	return fmt.Sprintf("%s-%s", cluster, shortHash(fmt.Sprintf("%s/%d/%s", pool.Name, index, fingerprint)))
}

func (d *Docker) NodePoolActivity(ctx context.Context, project string, cluster *pb.Cluster) (map[string]PoolActivity, error) {
	clusterName := d.clusterName(project, cluster)
	server := clusterName + "-server"
	raw, err := d.kubectl(ctx, server, "get", "pods", "-A", "-o", "json")
	if err != nil {
		return nil, err
	}
	var pods core.PodList
	if err := json.Unmarshal(raw, &pods); err != nil {
		return nil, err
	}
	nodes, err := k3s.Nodes(ctx, d.docker, server)
	if err != nil {
		return nil, err
	}
	present := map[string]bool{}
	for _, node := range nodes.Items {
		present[node.Name] = true
	}
	out := map[string]PoolActivity{}
	for _, pool := range cluster.NodePools {
		tail := agentName(clusterName, pool, pool.InitialNodeCount-1)
		activity := PoolActivity{IdleTail: present[tail] && pool.InitialNodeCount > 0}
		for _, pod := range pods.Items {
			if pod.Status.Phase == core.PodSucceeded || pod.Status.Phase == core.PodFailed || daemonPod(pod) {
				continue
			}
			if pod.Spec.NodeName == tail {
				activity.IdleTail = false
			}
			if pod.Spec.NodeName == "" && pod.Status.Phase == core.PodPending && matchesPool(pod, pool) {
				for _, condition := range pod.Status.Conditions {
					if condition.Type == core.PodScheduled && condition.Status == core.ConditionFalse && condition.Reason == core.PodReasonUnschedulable {
						activity.Pending = true
					}
				}
			}
		}
		out[pool.Name] = activity
	}
	return out, nil
}

func daemonPod(pod core.Pod) bool {
	return slices.ContainsFunc(pod.OwnerReferences, func(owner metav1.OwnerReference) bool { return owner.Kind == "DaemonSet" })
}

func matchesPool(pod core.Pod, pool *pb.NodePool) bool {
	for key, value := range pod.Spec.NodeSelector {
		actual := pool.GetConfig().GetLabels()[key]
		switch key {
		case "cloud.google.com/gke-nodepool":
			actual = pool.Name
		case "node.kubernetes.io/instance-type":
			actual = pool.GetConfig().GetMachineType()
		case "kubernetes.io/os":
			actual = "linux"
		}
		if actual != value {
			return false
		}
	}
	for _, taint := range pool.GetConfig().GetTaints() {
		if taint.Effect == pb.NodeTaint_PREFER_NO_SCHEDULE {
			continue
		}
		if !slices.ContainsFunc(pod.Spec.Tolerations, func(t core.Toleration) bool {
			effect := core.TaintEffectNoSchedule
			if taint.Effect == pb.NodeTaint_NO_EXECUTE {
				effect = core.TaintEffectNoExecute
			}
			return t.ToleratesTaint(klog.Background(), &core.Taint{Key: taint.Key, Value: taint.Value, Effect: effect}, false)
		}) {
			return false
		}
	}
	return true
}
