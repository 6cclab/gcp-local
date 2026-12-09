package autoscaling

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/cloudwatch"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func (s *Service) registerPolicies() {
	register(s, "PutScalingPolicy", putPolicy)
	register(s, "DeletePolicy", func(r request, in *DeletePolicyType) (*empty, error) {
		g, err := policyGroup(r, in.AutoScalingGroupName, in.PolicyName)
		if err != nil || g == nil {
			return nil, err
		}
		for name, p := range g.Policies {
			if name == in.PolicyName || p.PolicyARN == in.PolicyName {
				if err := deletePolicyAlarms(r, p.Alarms); err != nil {
					return nil, err
				}
				delete(g.Policies, name)
				return nil, g.save(r)
			}
		}
		return nil, nil
	})
	register(s, "DescribePolicies", describePolicies)
	register(s, "ExecutePolicy", executePolicy)
}

func putPolicy(r request, in *PutScalingPolicyType) (*PolicyARNType, error) {
	g, err := requireGroup(r, in.AutoScalingGroupName)
	if err != nil {
		return nil, err
	}
	if in.PolicyName == "" {
		return nil, invalid("PolicyName is required")
	}
	old := g.Policies[in.PolicyName]
	var p ScalingPolicy
	if err := copyFields(in, &p); err != nil {
		return nil, err
	}
	if p.PolicyType == "" {
		p.PolicyType = "SimpleScaling"
	}
	p.Enabled = ptr(otherwise(p.Enabled, true))
	p.PolicyARN = old.PolicyARN
	if p.PolicyARN == "" {
		p.PolicyARN = g.arn(r, "scalingPolicy", p.PolicyName)
	}
	switch p.PolicyType {
	case "SimpleScaling":
		if p.ScalingAdjustment == nil || !validAdjustment(p.AdjustmentType) {
			return nil, invalid("SimpleScaling policies require ScalingAdjustment and a valid AdjustmentType")
		}
	case "StepScaling":
		if len(p.StepAdjustments) == 0 || !validAdjustment(p.AdjustmentType) {
			return nil, invalid("StepScaling policies require StepAdjustments and a valid AdjustmentType")
		}
		if p.MetricAggregationType == "" {
			p.MetricAggregationType = "Average"
		}
		for _, step := range p.StepAdjustments {
			if step.ScalingAdjustment == nil || otherwise(step.MetricIntervalLowerBound, math.Inf(-1)) >= otherwise(step.MetricIntervalUpperBound, math.Inf(1)) {
				return nil, invalid("Invalid step adjustment bounds or scaling adjustment")
			}
		}
	case "TargetTrackingScaling":
		cfg := p.TargetTrackingConfiguration
		if cfg == nil || value(cfg.TargetValue) <= 0 || (cfg.PredefinedMetricSpecification == nil) == (cfg.CustomizedMetricSpecification == nil) {
			return nil, invalid("TargetTrackingScaling requires a positive TargetValue and one metric specification")
		}
		p.Alarms, err = putTrackingAlarms(r, p, old.Alarms)
		if err != nil {
			return nil, err
		}
	case "PredictiveScaling":
		// Predictive scaling configurations are retained for describe and IaC.
	default:
		return nil, invalid("Unknown policy type %s", p.PolicyType)
	}
	var obsolete []Alarm
	for _, alarm := range old.Alarms {
		if !slices.Contains(p.Alarms, alarm) {
			obsolete = append(obsolete, alarm)
		}
	}
	if err := deletePolicyAlarms(r, obsolete); err != nil {
		return nil, err
	}
	g.Policies[p.PolicyName] = p
	return &PolicyARNType{PolicyARN: p.PolicyARN, Alarms: p.Alarms}, g.save(r)
}

func describePolicies(r request, in *DescribePoliciesType) (*PoliciesType, error) {
	groups, err := list[group](r, "group")
	if err != nil {
		return nil, err
	}
	var out []ScalingPolicy
	for _, g := range groups {
		if in.AutoScalingGroupName != "" && in.AutoScalingGroupName != g.AutoScalingGroupName {
			continue
		}
		for _, name := range keys(g.Policies) {
			p := g.Policies[name]
			if (matches(in.PolicyNames, name) || slices.Contains(in.PolicyNames, p.PolicyARN)) && matches(in.PolicyTypes, p.PolicyType) {
				out = append(out, p)
			}
		}
	}
	items, next, err := page(out, in.NextToken, in.MaxRecords)
	return &PoliciesType{ScalingPolicies: items, NextToken: next}, err
}

func executePolicy(r request, in *ExecutePolicyType) (*empty, error) {
	g, err := policyGroup(r, in.AutoScalingGroupName, in.PolicyName)
	if err != nil {
		return nil, err
	}
	if g == nil {
		return nil, invalid("Auto Scaling group for policy %s not found", in.PolicyName)
	}
	for _, p := range g.Policies {
		if p.PolicyName == in.PolicyName || p.PolicyARN == in.PolicyName {
			return nil, g.applyPolicy(r, p, in.MetricValue, in.BreachThreshold, "", value(in.HonorCooldown))
		}
	}
	return nil, invalid("Scaling policy %s not found", in.PolicyName)
}

func (s *Service) Receive(ctx context.Context, target string, message awslocal.Message) error {
	dest, err := awslocal.ParseARN(target)
	if err != nil {
		return err
	}
	source, err := awslocal.ParseARN(message.Source)
	if err != nil || source.Service != "cloudwatch" || source.Account != dest.Account || source.Region != dest.Region || dest.Service != "autoscaling" {
		return fmt.Errorf("invalid source for Auto Scaling policy %s", target)
	}
	groupName, name, ok := parsePolicyResource(dest.Resource)
	if !ok {
		return fmt.Errorf("invalid Auto Scaling policy ARN %s", target)
	}
	var event struct {
		AlarmName  string
		Threshold  *float64
		Datapoints []float64
	}
	if err := json.Unmarshal(message.Body, &event); err != nil {
		return err
	}
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: dest.Account, Region: dest.Region})
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.request(ctx, nil)
	if err != nil {
		return err
	}
	g, err := requireGroup(r, groupName)
	if err != nil {
		return err
	}
	p := g.Policies[name]
	if p.PolicyARN != target {
		return invalid("Scaling policy %s not found", target)
	}
	return g.applyPolicy(r, p, aggregate(event.Datapoints, p.MetricAggregationType), event.Threshold, event.AlarmName, true)
}

func parsePolicyResource(resource string) (group, name string, ok bool) {
	if !strings.HasPrefix(resource, "scalingPolicy:") {
		return "", "", false
	}
	_, rest, found := strings.Cut(resource, ":autoScalingGroupName/")
	if !found {
		return "", "", false
	}
	return strings.Cut(rest, ":policyName/")
}

func policyGroup(r request, groupName, policy string) (*group, error) {
	if groupName == "" {
		a, err := awslocal.ParseARN(policy)
		if err != nil || a.Service != "autoscaling" || a.Account != r.Account || a.Region != r.Region {
			return nil, invalid("AutoScalingGroupName is required when specifying a policy name")
		}
		groupName, _, _ = parsePolicyResource(a.Resource)
	}
	return load[group](r, "group", groupName)
}

func aggregate(points []float64, stat string) *float64 {
	if len(points) == 0 {
		return nil
	}
	switch stat {
	case "Minimum":
		return ptr(slices.Min(points))
	case "Maximum":
		return ptr(slices.Max(points))
	}
	sum := 0.0
	for _, v := range points {
		sum += v
	}
	return ptr(sum / float64(len(points)))
}

func (g *group) applyPolicy(r request, p ScalingPolicy, metric, threshold *float64, alarm string, honor bool) error {
	if !value(p.Enabled) || g.suspended("AlarmNotification") || g.Status != "" {
		return nil
	}
	now := r.s.now()
	desired := value(g.DesiredCapacity)
	next := desired
	switch p.PolicyType {
	case "SimpleScaling":
		if honor && (g.cooling(now, otherwise(p.Cooldown, value(g.DefaultCooldown))) || g.scalingInProgress()) {
			return nil
		}
		next = adjust(desired, value(p.ScalingAdjustment), p)
	case "StepScaling":
		if threshold == nil || metric == nil {
			if alarm != "" {
				return nil
			}
			return invalid("Step scaling requires a metric value and breach threshold")
		}
		if step := matchingStep(p.StepAdjustments, *metric-*threshold); step != nil {
			next = adjust(desired, value(step.ScalingAdjustment), p)
		}
	case "TargetTrackingScaling":
		if metric == nil {
			return nil
		}
		if alarm != "" && !slices.ContainsFunc(p.Alarms, func(a Alarm) bool { return a.AlarmName == alarm }) {
			return nil
		}
		cfg := p.TargetTrackingConfiguration
		ratio := *metric / value(cfg.TargetValue)
		next = int(math.Ceil(float64(max(1, desired)) * ratio))
		if strings.Contains(alarm, "-AlarmHigh-") && next <= desired || strings.Contains(alarm, "-AlarmLow-") && next >= desired ||
			next < desired && value(cfg.DisableScaleIn) {
			return nil
		}
	default:
		return nil
	}
	if p.PolicyType != "SimpleScaling" && next != desired {
		warmup := max(0, otherwise(p.EstimatedInstanceWarmup, otherwise(g.DefaultInstanceWarmup, value(g.DefaultCooldown))))
		warming := 0
		for _, m := range g.Members {
			if m.active() && (m.LifecycleState != "InService" || now.Before(m.InService.Add(seconds(warmup)))) {
				warming++
			}
		}
		if next < desired && (warming > 0 || g.cooling(now, value(g.DefaultCooldown))) {
			return nil
		}
		if next > desired {
			next = max(desired, next-warming)
		}
	}
	next = min(value(g.MaxSize), max(value(g.MinSize), next))
	if next == desired {
		return nil
	}
	g.DesiredCapacity = ptr(next)
	g.LastScaling = now
	return g.save(r)
}

func (g *group) scalingInProgress() bool {
	for _, m := range g.Members {
		if strings.HasPrefix(m.LifecycleState, "Pending") || strings.HasPrefix(m.LifecycleState, "Terminating") {
			return true
		}
	}
	return false
}

func validAdjustment(s string) bool {
	return s == "ChangeInCapacity" || s == "ExactCapacity" || s == "PercentChangeInCapacity"
}

func adjust(capacity, change int, p ScalingPolicy) int {
	switch p.AdjustmentType {
	case "ExactCapacity":
		return change
	case "PercentChangeInCapacity":
		amount := int(float64(capacity) * math.Abs(float64(change)) / 100)
		if change != 0 {
			amount = max(1, amount, value(p.MinAdjustmentMagnitude))
		}
		if change < 0 {
			amount = -amount
		}
		return capacity + amount
	default:
		return capacity + change
	}
}

func matchingStep(steps []StepAdjustment, delta float64) *StepAdjustment {
	for _, step := range steps {
		low, high := otherwise(step.MetricIntervalLowerBound, math.Inf(-1)), otherwise(step.MetricIntervalUpperBound, math.Inf(1))
		if delta >= 0 && low <= delta && delta < high || delta < 0 && low < delta && delta <= high {
			return &step
		}
	}
	return nil
}

func putTrackingAlarms(r request, p ScalingPolicy, old []Alarm) ([]Alarm, error) {
	table := r.s.options.CloudWatch
	if table == nil {
		return nil, invalid("CloudWatch is unavailable")
	}
	base, err := trackingMetric(p)
	if err != nil {
		return nil, err
	}
	types := []string{"High", "Low"}
	if value(p.TargetTrackingConfiguration.DisableScaleIn) {
		types = types[:1]
	}
	var out, created []Alarm
	for _, side := range types {
		in := base
		prefix := "TargetTracking-" + p.AutoScalingGroupName + "-Alarm" + side + "-"
		in.AlarmName = prefix + uuid.NewString()
		for _, a := range old {
			if strings.HasPrefix(a.AlarmName, prefix) {
				in.AlarmName = a.AlarmName
				break
			}
		}
		in.ComparisonOperator = "GreaterThanThreshold"
		in.EvaluationPeriods = ptr(int32(3))
		in.Threshold = p.TargetTrackingConfiguration.TargetValue
		if side == "Low" {
			in.ComparisonOperator = "LessThanThreshold"
			in.EvaluationPeriods = ptr(int32(15))
			in.Threshold = ptr(value(in.Threshold) * 0.9)
		}
		if err := callCloudWatch(r, "PutMetricAlarm", in); err != nil {
			_ = deletePolicyAlarms(r, created)
			return nil, err
		}
		a := Alarm{AlarmName: in.AlarmName, AlarmARN: awslocal.MakeARN("cloudwatch", r.Region, r.Account, "alarm:"+in.AlarmName)}
		out = append(out, a)
		if !slices.Contains(old, a) {
			created = append(created, a)
		}
	}
	return out, nil
}

func trackingMetric(p ScalingPolicy) (cloudwatch.PutMetricAlarmInput, error) {
	in := cloudwatch.PutMetricAlarmInput{ActionsEnabled: p.Enabled, AlarmActions: []string{p.PolicyARN}, TreatMissingData: "missing",
		Period: ptr(int32(60)), Statistic: "Average"}
	cfg := p.TargetTrackingConfiguration
	if c := cfg.CustomizedMetricSpecification; c != nil {
		if len(c.Metrics) > 0 {
			if err := copyFields(c.Metrics, &in.Metrics); err != nil {
				return in, err
			}
			in.Period, in.Statistic = nil, ""
			return in, nil
		}
		in.Namespace, in.MetricName, in.Statistic, in.Unit = c.Namespace, c.MetricName, c.Statistic, c.Unit
		in.Period = ptr(int32(otherwise(c.Period, 60)))
		return in, copyFields(c.Dimensions, &in.Dimensions)
	}
	metric := cfg.PredefinedMetricSpecification
	in.Namespace = "AWS/EC2"
	in.Dimensions = []cloudwatch.Dimension{{Name: "AutoScalingGroupName", Value: p.AutoScalingGroupName}}
	switch metric.PredefinedMetricType {
	case "ASGAverageCPUUtilization":
		in.MetricName = "CPUUtilization"
	case "ASGAverageCPUUtilizationHighResolution":
		in.MetricName, in.Period = "CPUUtilization", ptr(int32(10))
	case "ASGAverageNetworkIn":
		in.MetricName = "NetworkIn"
	case "ASGAverageNetworkOut":
		in.MetricName = "NetworkOut"
	case "ALBRequestCountPerTarget":
		loadBalancer, targetGroup, ok := strings.Cut(metric.ResourceLabel, "/targetgroup/")
		if !ok {
			return in, invalid("ALBRequestCountPerTarget requires a load balancer and target group resource label")
		}
		in.Namespace, in.MetricName, in.Statistic = "AWS/ApplicationELB", "RequestCountPerTarget", "Sum"
		in.Dimensions = []cloudwatch.Dimension{{Name: "LoadBalancer", Value: loadBalancer}, {Name: "TargetGroup", Value: "targetgroup/" + targetGroup}}
	default:
		return in, invalid("Unsupported predefined metric %s", metric.PredefinedMetricType)
	}
	return in, nil
}

func deletePolicyAlarms(r request, alarms []Alarm) error {
	if len(alarms) == 0 {
		return nil
	}
	names := make([]string, 0, len(alarms))
	for _, a := range alarms {
		names = append(names, a.AlarmName)
	}
	return callCloudWatch(r, "DeleteAlarms", map[string][]string{"AlarmNames": names})
}

func callCloudWatch(r request, action string, in any) error {
	if r.s.options.CloudWatch == nil {
		return invalid("CloudWatch is unavailable")
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	_, err = r.s.options.CloudWatch.CallJSON(protocol.WithAuthorizer(r, nil), action, body)
	return err
}
