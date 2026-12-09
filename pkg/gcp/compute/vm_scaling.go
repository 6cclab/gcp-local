package compute

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"github.com/robfig/cron/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/6cclab/stackyard/pkg/containers"
)

type MonitoringReader interface {
	ListTimeSeries(context.Context, *monitoringpb.ListTimeSeriesRequest) (*monitoringpb.ListTimeSeriesResponse, error)
}

type scalingSample struct {
	at   time.Time
	size int32
}

type scalingState struct {
	lastResize time.Time
	samples    []scalingSample
}

func replicaLimit(value *computepb.FixedOrPercent, size int32, fallback int32, roundUp bool) int32 {
	if value == nil {
		return fallback
	}
	if value.Percent != nil {
		number := float64(size) * float64(value.GetPercent()) / 100
		if roundUp {
			number = math.Ceil(number)
		}
		return max(0, int32(number))
	}
	return max(0, value.GetFixed())
}

func scheduledReplicas(policy *computepb.AutoscalingPolicy, now time.Time) int32 {
	var replicas int32
	for _, schedule := range policy.GetScalingSchedules() {
		if schedule.GetDisabled() || schedule.GetDurationSec() <= 0 {
			continue
		}
		zone := schedule.GetTimeZone()
		if zone == "" {
			zone = "UTC"
		}
		expression, err := cron.ParseStandard("CRON_TZ=" + zone + " " + schedule.GetSchedule())
		if err != nil {
			continue
		}
		window := time.Duration(schedule.GetDurationSec()) * time.Second
		if start := expression.Next(now.Add(-window)); !start.IsZero() && !start.After(now) {
			replicas = max(replicas, schedule.GetMinRequiredReplicas())
		}
	}
	return replicas
}

func scaleRecommendation(policy *computepb.AutoscalingPolicy, size, demand int32, now time.Time, state scalingState) (int32, scalingState) {
	minimum := max(0, policy.GetMinNumReplicas(), scheduledReplicas(policy, now))
	maximum := max(policy.GetMaxNumReplicas(), max(0, policy.GetMinNumReplicas()))
	desired := min(maximum, max(minimum, demand))
	stabilize := 600 * time.Second
	if policy.StabilizationPeriodSec != nil {
		stabilize = time.Duration(policy.GetStabilizationPeriodSec()) * time.Second
	}
	control := policy.GetScaleInControl()
	window := time.Duration(control.GetTimeWindowSec()) * time.Second
	samples := make([]scalingSample, 0, len(state.samples)+2)
	for _, sample := range state.samples {
		age := now.Sub(sample.at)
		if age < max(stabilize, window) {
			samples = append(samples, sample)
		}
	}
	state.samples = append(samples, scalingSample{now, desired})
	for _, sample := range samples {
		age := now.Sub(sample.at)
		if age < stabilize {
			desired = max(desired, sample.size)
		}
		if age < window && control.GetMaxScaledInReplicas() != nil {
			desired = max(desired, sample.size-replicaLimit(control.GetMaxScaledInReplicas(), sample.size, 0, false))
		}
	}
	if window > 0 && control.GetMaxScaledInReplicas() != nil {
		desired = max(desired, size-replicaLimit(control.GetMaxScaledInReplicas(), size, 0, false))
	}
	desired = min(maximum, desired)
	cooldown := 60 * time.Second
	if policy.CoolDownPeriodSec != nil {
		cooldown = time.Duration(policy.GetCoolDownPeriodSec()) * time.Second
	}
	switch {
	case policy.GetMode() == "OFF":
		return size, state
	case policy.GetMode() == "ONLY_SCALE_OUT" && desired < size:
		return size, state
	case !state.lastResize.IsZero() && now.Sub(state.lastResize) < cooldown && size >= minimum && size <= maximum:
		return size, state
	}
	if desired != size {
		state.samples = append(state.samples, scalingSample{now, size})
	}
	return desired, state
}

func utilizationReplicas(size int32, utilization, target float64) int32 {
	if utilization < 0 || target <= 0 || math.IsNaN(utilization) || math.IsNaN(target) {
		return size
	}
	return int32(min(math.MaxInt32, math.Ceil(float64(size)*utilization/target)))
}

func (s *Service) metricDemand(ctx context.Context, project string, size int32, members []managedVM, policy *computepb.AutoscalingPolicy, now time.Time) (int32, error) {
	var demand int32
	var measured bool
	if source, ok := s.opts.VM.Runtime.(interface {
		Stats(context.Context, map[string]string) ([]containers.Stat, error)
	}); ok && policy.GetCpuUtilization().GetUtilizationTarget() > 0 {
		stats, err := source.Stats(ctx, s.vmLabels(project))
		if err != nil {
			return size, err
		}
		byName := make(map[string]float64, len(stats))
		for _, stat := range stats {
			if stat.CPUPercent != nil { // a container without a reading doesn't count toward the average
				byName[stat.Name] = *stat.CPUPercent
			}
		}
		var total float64
		var count int
		for _, member := range members {
			if cpu, ok := byName[s.vmDockerName(member.vm.GetId())]; ok {
				machine, _ := machineType(project, resourceName(member.scope), resourceName(member.vm.GetMachineType()))
				total += cpu / (100 * float64(max(1, machine.GetGuestCpus())))
				count++
			}
		}
		if count > 0 {
			demand = int32(math.Ceil(float64(size) * total / float64(count) / policy.GetCpuUtilization().GetUtilizationTarget()))
			measured = true
		}
	}
	for _, metric := range policy.GetCustomMetricUtilizations() {
		if s.opts.VM.Monitoring == nil {
			break
		}
		value, count, err := s.readScalingMetric(ctx, project, members, metric, now)
		if err != nil {
			return size, err
		}
		if count == 0 {
			continue
		}
		if assignment := metric.GetSingleInstanceAssignment(); assignment > 0 {
			demand = max(demand, int32(math.Ceil(value/assignment)))
			measured = true
		} else if target := metric.GetUtilizationTarget(); target > 0 {
			demand = max(demand, utilizationReplicas(size, value/float64(count), target))
			measured = true
		}
	}
	if !measured && (policy.CpuUtilization != nil || policy.LoadBalancingUtilization != nil || len(policy.CustomMetricUtilizations) > 0) {
		return size, nil
	}
	return demand, nil
}

func (s *Service) readScalingMetric(ctx context.Context, project string, members []managedVM, metric *computepb.AutoscalingPolicyCustomMetricUtilization, now time.Time) (float64, int, error) {
	filter := fmt.Sprintf("metric.type = %q", metric.GetMetric())
	if metric.GetFilter() != "" {
		filter += " AND " + metric.GetFilter()
	}
	req := &monitoringpb.ListTimeSeriesRequest{
		Name: "projects/" + project, Filter: filter, View: monitoringpb.ListTimeSeriesRequest_FULL,
		Interval: &monitoringpb.TimeInterval{StartTime: timestamppb.New(now.Add(-5 * time.Minute)), EndTime: timestamppb.New(now)},
	}
	if strings.HasPrefix(metric.GetUtilizationTargetType(), "DELTA_PER_") {
		aligner := monitoringpb.Aggregation_ALIGN_RATE
		req.Aggregation = &monitoringpb.Aggregation{AlignmentPeriod: durationpb.New(time.Minute), PerSeriesAligner: aligner}
	}
	ids := map[string]bool{}
	for _, member := range members {
		ids[fmt.Sprint(member.vm.GetId())] = true
	}
	var total float64
	var count int
	for {
		resp, err := s.opts.VM.Monitoring.ListTimeSeries(ctx, req)
		if err != nil {
			return 0, 0, err
		}
		for _, series := range resp.TimeSeries {
			if series.GetResource().GetType() == "gce_instance" && !ids[series.GetResource().GetLabels()["instance_id"]] {
				continue
			}
			if len(series.Points) == 0 {
				continue
			}
			value := series.Points[0].GetValue()
			number := value.GetDoubleValue() + float64(value.GetInt64Value())
			if metric.GetUtilizationTargetType() == "DELTA_PER_MINUTE" {
				number *= 60
			}
			total += number
			count++
		}
		req.PageToken = resp.NextPageToken
		if req.PageToken == "" {
			return total, count, nil
		}
	}
}

func (s *Service) tickManagersLocked(db *sql.DB, project string, now time.Time) error {
	autoscalers, err := s.vm.autoscalers.listLocked(db, "")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var errs []error
	for _, autoscaler := range autoscalers {
		link := canonical(project, autoscaler.GetTarget())
		if link != "" && !strings.Contains(link, "/") {
			owner, _ := parseRef(autoscaler.GetSelfLink())
			link = selfLink(project, owner.Scope, "instanceGroupManagers", link)
		}
		ref, ok := parseRef(link)
		policy := autoscaler.GetAutoscalingPolicy()
		if !ok || ref.Project != project || ref.Collection != "instanceGroupManagers" || policy == nil || policy.GetMaxNumReplicas() <= 0 {
			continue
		}
		manager, found, err := s.vm.managers.load(db, ref.Scope, ref.Name)
		if err != nil || !found {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, s.scaleManagerLocked(ctx, db, project, ref.Scope, manager, autoscaler, now))
	}
	managers, err := s.vm.managers.listLocked(db, "")
	errs = append(errs, err)
	for _, manager := range managers {
		if manager.GetUpdatePolicy().GetType() == "PROACTIVE" {
			ref, _ := parseRef(manager.GetSelfLink())
			errs = append(errs, s.rollManagerLocked(db, project, ref.Scope, manager))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) scaleManagerLocked(ctx context.Context, db *sql.DB, project, scope string, manager *computepb.InstanceGroupManager, autoscaler *computepb.Autoscaler, now time.Time) error {
	size := manager.GetTargetSize()
	policy := autoscaler.GetAutoscalingPolicy()
	members, err := s.managedVMsLocked(db, project, manager.GetSelfLink())
	if err != nil || len(members) != int(size) {
		return err
	}
	demand, err := s.metricDemand(ctx, project, size, members, policy, now)
	if err != nil {
		return err
	}
	key := autoscaler.GetSelfLink()
	state := s.vm.scaling[key]
	desired, state := scaleRecommendation(policy, size, demand, now, state)
	s.vm.scaling[key] = state
	if desired != size {
		template, err := s.managerTemplateLocked(project, scope, manager)
		if err != nil {
			return err
		}
		manager.TargetSize = proto.Int32(desired)
		if _, err = s.applyManagerSizeLocked(db, project, scope, manager, template, "resize"); err != nil {
			return err
		}
		state.lastResize = now
		s.vm.scaling[key] = state
	}
	if autoscaler.RecommendedSize != nil && autoscaler.GetRecommendedSize() == desired {
		return nil
	}
	autoscaler.RecommendedSize = proto.Int32(desired)
	ref, _ := parseRef(key)
	return s.vm.autoscalers.save(db, ref.Scope, autoscaler)
}
