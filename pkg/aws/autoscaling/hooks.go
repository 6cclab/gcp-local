package autoscaling

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

const (
	launchingHook   = "autoscaling:EC2_INSTANCE_LAUNCHING"
	terminatingHook = "autoscaling:EC2_INSTANCE_TERMINATING"
)

type hookAction struct {
	Token         string
	Expires       time.Time
	Deadline      time.Time
	Heartbeat     int
	DefaultResult string
}

func (s *Service) registerHooks() {
	register(s, "PutLifecycleHook", func(r request, in *PutLifecycleHookType) (*PutLifecycleHookAnswer, error) {
		g, err := requireGroup(r, in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		hook := g.Hooks[in.LifecycleHookName]
		if err := copyFields(in, &hook); err != nil {
			return nil, err
		}
		if err := g.putHook(hook); err != nil {
			return nil, err
		}
		return nil, g.save(r)
	})
	register(s, "DeleteLifecycleHook", func(r request, in *DeleteLifecycleHookType) (*DeleteLifecycleHookAnswer, error) {
		g, err := load[group](r, "group", in.AutoScalingGroupName)
		if err != nil || g == nil {
			return nil, err
		}
		delete(g.Hooks, in.LifecycleHookName)
		for _, m := range g.Members {
			if action, ok := m.HookActions[in.LifecycleHookName]; ok {
				if err := g.completeHook(r, m, in.LifecycleHookName, action.DefaultResult); err != nil {
					return nil, err
				}
			}
		}
		return nil, g.save(r)
	})
	register(s, "DescribeLifecycleHooks", func(r request, in *DescribeLifecycleHooksType) (*DescribeLifecycleHooksAnswer, error) {
		g, err := load[group](r, "group", in.AutoScalingGroupName)
		out := &DescribeLifecycleHooksAnswer{}
		if err != nil || g == nil {
			return out, err
		}
		for _, name := range keys(g.Hooks) {
			if matches(in.LifecycleHookNames, name) {
				out.LifecycleHooks = append(out.LifecycleHooks, g.Hooks[name])
			}
		}
		return out, nil
	})
	register(s, "CompleteLifecycleAction", func(r request, in *CompleteLifecycleActionType) (*CompleteLifecycleActionAnswer, error) {
		g, m, err := findHookAction(r, in.AutoScalingGroupName, in.LifecycleHookName, in.InstanceId, in.LifecycleActionToken)
		if err != nil {
			return nil, err
		}
		if in.LifecycleActionResult != "CONTINUE" && in.LifecycleActionResult != "ABANDON" {
			return nil, invalid("LifecycleActionResult must be CONTINUE or ABANDON")
		}
		if err := g.completeHook(r, m, in.LifecycleHookName, in.LifecycleActionResult); err != nil {
			return nil, err
		}
		return nil, g.save(r)
	})
	register(s, "RecordLifecycleActionHeartbeat", func(r request, in *RecordLifecycleActionHeartbeatType) (*RecordLifecycleActionHeartbeatAnswer, error) {
		g, m, err := findHookAction(r, in.AutoScalingGroupName, in.LifecycleHookName, in.InstanceId, in.LifecycleActionToken)
		if err != nil {
			return nil, err
		}
		a := m.HookActions[in.LifecycleHookName]
		a.Expires = r.s.now().Add(seconds(a.Heartbeat))
		if a.Expires.After(a.Deadline) {
			a.Expires = a.Deadline
		}
		m.HookActions[in.LifecycleHookName] = a
		return nil, g.save(r)
	})
	s.registerNotifications()
}

func (g *group) putHook(h LifecycleHook) error {
	if h.LifecycleHookName == "" || h.LifecycleTransition != launchingHook && h.LifecycleTransition != terminatingHook {
		return invalid("A lifecycle hook name and a valid lifecycle transition are required")
	}
	timeout := otherwise(h.HeartbeatTimeout, 3600)
	if timeout < 30 || timeout > 7200 {
		return invalid("HeartbeatTimeout must be between 30 and 7200 seconds")
	}
	if h.DefaultResult == "" {
		h.DefaultResult = "ABANDON"
	}
	if h.DefaultResult != "CONTINUE" && h.DefaultResult != "ABANDON" {
		return invalid("DefaultResult must be CONTINUE or ABANDON")
	}
	h.AutoScalingGroupName = g.AutoScalingGroupName
	h.HeartbeatTimeout, h.GlobalTimeout = ptr(timeout), ptr(min(172800, 100*timeout))
	g.Hooks[h.LifecycleHookName] = h
	return nil
}

func (g *group) beginHooks(r request, m *member, transition string) bool {
	m.HookActions = nil
	now := r.s.now()
	for _, name := range keys(g.Hooks) {
		h := g.Hooks[name]
		if h.LifecycleTransition != transition {
			continue
		}
		action := hookAction{Token: uuid.NewString(), Expires: now.Add(seconds(value(h.HeartbeatTimeout))),
			Deadline: now.Add(seconds(value(h.GlobalTimeout))), Heartbeat: value(h.HeartbeatTimeout), DefaultResult: h.DefaultResult}
		if m.HookActions == nil {
			m.HookActions = map[string]hookAction{}
		}
		m.HookActions[name] = action
		detail := map[string]any{"LifecycleActionToken": action.Token, "AutoScalingGroupName": g.AutoScalingGroupName,
			"LifecycleHookName": name, "EC2InstanceId": m.InstanceId, "LifecycleTransition": transition}
		origin, destination := "EC2", "AutoScalingGroup"
		title := "EC2 Instance-launch Lifecycle Action"
		if transition == terminatingHook {
			title, origin, destination = "EC2 Instance-terminate Lifecycle Action", "AutoScalingGroup", "EC2"
		}
		if m.Warm {
			if transition == launchingHook {
				destination = "WarmPool"
			} else {
				origin = "WarmPool"
			}
		}
		if m.FromWarm {
			origin = "WarmPool"
		}
		detail["Origin"], detail["Destination"] = origin, destination
		if h.NotificationMetadata != "" {
			detail["NotificationMetadata"] = h.NotificationMetadata
		}
		g.event(r, title, detail)
		if h.NotificationTargetARN != "" {
			g.enqueue(r, h.NotificationTargetARN, h.RoleARN, detail)
		}
	}
	if len(m.HookActions) == 0 {
		return false
	}
	if transition == terminatingHook {
		m.LifecycleState = "Terminating:Wait"
	} else {
		m.LifecycleState += ":Wait"
	}
	return true
}

func findHookAction(r request, groupName, name, id, token string) (*group, *member, error) {
	g, err := requireGroup(r, groupName)
	if err != nil {
		return nil, nil, err
	}
	if id != "" || token != "" {
		for _, m := range g.Members {
			a, ok := m.HookActions[name]
			if ok && r.s.now().Before(a.Expires) && (token == "" || a.Token == token) && (id == "" || id == m.InstanceId) {
				return g, m, nil
			}
		}
	}
	return nil, nil, invalid("No active Lifecycle Action found with instance ID or token")
}

func (g *group) expireHooks(r request, m *member) error {
	for _, name := range keys(m.HookActions) {
		a, active := m.HookActions[name]
		if active && !r.s.now().Before(a.Expires) {
			if err := g.completeHook(r, m, name, a.DefaultResult); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *group) completeHook(r request, m *member, name, result string) error {
	delete(m.HookActions, name)
	if result == "ABANDON" || len(m.HookActions) == 0 {
		m.HookActions = nil
		return g.finishTransition(r, m, result)
	}
	return nil
}

func (g *group) finishTransition(r request, m *member, result string) error {
	if strings.HasPrefix(m.LifecycleState, "Terminating") {
		return g.terminate(r, m)
	}
	if result == "ABANDON" {
		g.finishActivity(r, m.ActivityID, "Cancelled", "A launching lifecycle action was abandoned")
		g.instanceEvent(r, "launch", "Failed", m)
		return g.beginTermination(r, m, "A launching lifecycle action was abandoned")
	}
	if m.Warm {
		if g.WarmPoolConfiguration != nil && g.WarmPoolConfiguration.PoolState == "Running" {
			m.LifecycleState = "Warmed:Running"
			g.finishActivity(r, m.ActivityID, "Successful", "")
			g.instanceEvent(r, "launch", "Successful", m)
			return nil
		}
		return g.stopWarm(r, m)
	}
	g.inService(r, m)
	return nil
}

func (g *group) event(r request, detailType string, detail map[string]any) {
	target := awslocal.MakeARN("events", r.Region, r.Account, "event-bus/default")
	resources := []string{g.AutoScalingGroupARN}
	if id, _ := detail["EC2InstanceId"].(string); id != "" {
		resources = append(resources, awslocal.MakeARN("ec2", r.Region, r.Account, "instance/"+id))
	}
	g.enqueue(r, target, "", map[string]any{"source": "aws.autoscaling", "detail-type": detailType,
		"resources": resources, "time": r.s.now().UTC().Format(time.RFC3339), "detail": detail})
}

func (g *group) enqueue(r request, target, role string, payload any) {
	if r.deliveries == nil {
		return
	}
	body, _ := json.Marshal(payload)
	*r.deliveries = append(*r.deliveries, delivery{target: target, message: awslocal.Message{
		Body: body, Source: g.AutoScalingGroupARN, SourceAccount: r.Account, RoleARN: role,
	}})
}

func (g *group) instanceEvent(r request, operation, status string, m *member) {
	verb := "Launch"
	if operation == "terminate" {
		verb = "Terminate"
	}
	id := ""
	if m != nil {
		id = m.InstanceId
	}
	detail := map[string]any{"AutoScalingGroupName": g.AutoScalingGroupName, "EC2InstanceId": id,
		"StatusCode": status, "AutoScalingGroupARN": g.AutoScalingGroupARN}
	if len(g.Activities) > 0 {
		a := g.Activities[0]
		if m != nil {
			for _, item := range g.Activities {
				if item.ActivityId == m.ActivityID {
					a = item
					break
				}
			}
		}
		detail["ActivityId"], detail["Cause"], detail["Description"] = a.ActivityId, a.Cause, a.Description
		detail["StartTime"], detail["EndTime"], detail["StatusMessage"] = a.StartTime, a.EndTime, a.StatusMessage
	}
	eventStatus := status
	if status == "Failed" {
		eventStatus = "Unsuccessful"
	}
	if m != nil {
		detail["Details"] = map[string]string{"Availability Zone": m.AvailabilityZone, "Subnet ID": m.Subnet}
	}
	g.event(r, "EC2 Instance "+verb+" "+eventStatus, detail)
	eventType := fmt.Sprintf("autoscaling:EC2_INSTANCE_%s", strings.ToUpper(verb))
	if status == "Failed" {
		eventType += "_ERROR"
	}
	detail["Event"], detail["AccountId"] = eventType, r.Account
	for _, topic := range keys(g.Notifications) {
		if matches(g.Notifications[topic], eventType) {
			g.enqueue(r, topic, "", detail)
		}
	}
}

var notificationTypes = []string{"autoscaling:EC2_INSTANCE_LAUNCH", "autoscaling:EC2_INSTANCE_LAUNCH_ERROR",
	"autoscaling:EC2_INSTANCE_TERMINATE", "autoscaling:EC2_INSTANCE_TERMINATE_ERROR", "autoscaling:TEST_NOTIFICATION"}

func (s *Service) registerNotifications() {
	register(s, "PutNotificationConfiguration", func(r request, in *PutNotificationConfigurationType) (*empty, error) {
		g, err := requireGroup(r, in.AutoScalingGroupName)
		if err != nil {
			return nil, err
		}
		arn, err := awslocal.ParseARN(in.TopicARN)
		if err != nil || arn.Service != "sns" || arn.Region != r.Region || len(in.NotificationTypes) == 0 {
			return nil, invalid("A regional SNS topic ARN and notification types are required")
		}
		for _, name := range in.NotificationTypes {
			if !matches(notificationTypes, name) {
				return nil, invalid("Invalid notification type %s", name)
			}
		}
		g.Notifications[in.TopicARN] = unique(in.NotificationTypes)
		g.enqueue(r, in.TopicARN, "", map[string]any{"Event": "autoscaling:TEST_NOTIFICATION",
			"AutoScalingGroupName": g.AutoScalingGroupName, "AccountId": r.Account})
		return nil, g.save(r)
	})
	register(s, "DeleteNotificationConfiguration", func(r request, in *DeleteNotificationConfigurationType) (*empty, error) {
		g, err := load[group](r, "group", in.AutoScalingGroupName)
		if err != nil || g == nil {
			return nil, err
		}
		delete(g.Notifications, in.TopicARN)
		return nil, g.save(r)
	})
	register(s, "DescribeNotificationConfigurations", func(r request, in *DescribeNotificationConfigurationsType) (*DescribeNotificationConfigurationsAnswer, error) {
		groups, err := list[group](r, "group")
		if err != nil {
			return nil, err
		}
		var out []NotificationConfiguration
		for _, g := range groups {
			if matches(in.AutoScalingGroupNames, g.AutoScalingGroupName) {
				for _, topic := range keys(g.Notifications) {
					for _, event := range g.Notifications[topic] {
						out = append(out, NotificationConfiguration{AutoScalingGroupName: g.AutoScalingGroupName, TopicARN: topic, NotificationType: event})
					}
				}
			}
		}
		items, next, err := page(out, in.NextToken, in.MaxRecords)
		return &DescribeNotificationConfigurationsAnswer{NotificationConfigurations: items, NextToken: next}, err
	})
}
