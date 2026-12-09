package ec2

import (
	"context"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/local"
)

func (s *Service) SetMetricSink(sink awslocal.MetricSink) { s.metricSink = sink }

type cpuInstance struct {
	scope                scope
	id, group, container string
}

func (s *Service) cpuInstances(now time.Time) []cpuInstance {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || len(s.guests) == 0 || !now.After(s.lastCPU) {
		return nil
	}
	s.lastCPU = now
	var instancesForMetrics []cpuInstance
	for sc := range s.scopes {
		items, err := transact(s, sc, func(r request) (*[]entry[instanceRecord], error) {
			items, err := records[instanceRecord](r, instances)
			return &items, err
		})
		if err != nil {
			continue
		}
		for _, item := range *items {
			v := item.data
			guest := s.guests[v.InstanceId]
			if guest == nil || v.State.Name != "running" {
				continue
			}
			m := cpuInstance{scope: sc, id: v.InstanceId, container: guest.name}
			for _, tag := range v.Tags {
				if tag.Key == "aws:autoscaling:groupName" {
					m.group = tag.Value
				}
			}
			instancesForMetrics = append(instancesForMetrics, m)
		}
	}
	return instancesForMetrics
}

// PublishCPU samples the runtime once a minute on the service clock.
func (s *Service) PublishCPU(ctx context.Context) {
	runtime, ok := s.options.Runtime.(interface {
		Stats(context.Context, map[string]string) ([]containers.Stat, error)
	})
	if !ok || s.metricSink == nil {
		return
	}
	now := s.now().Truncate(time.Minute)
	instances := s.cpuInstances(now)
	if len(instances) == 0 {
		return
	}
	stats, err := runtime.Stats(ctx, map[string]string{containers.LabelState: local.StateKey(s.stateDir), containers.LabelKind: "ec2-vm"})
	if err != nil {
		return
	}
	cpu := map[string]*float64{}
	for _, stat := range stats {
		cpu[stat.Name] = stat.CPUPercent
	}
	scopes := map[scope][]awslocal.Metric{}
	for _, instance := range instances {
		percent := cpu[instance.container]
		if percent == nil {
			continue
		}
		add := func(dim, value string) {
			scopes[instance.scope] = append(scopes[instance.scope], awslocal.Metric{Namespace: "AWS/EC2", Name: "CPUUtilization", Unit: "Percent",
				Dimensions: map[string]string{dim: value}, Timestamp: now, Value: min(100, max(0, *percent))})
		}
		add("InstanceId", instance.id)
		if instance.group != "" {
			add("AutoScalingGroupName", instance.group)
		}
	}
	for sc, metrics := range scopes {
		_ = s.metricSink.EmitMetrics(ctx, sc.account, sc.region, metrics...)
	}
}
