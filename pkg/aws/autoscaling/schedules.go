package autoscaling

import (
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

type schedule struct {
	ScheduledUpdateGroupAction
	Next time.Time
}

func (s *Service) registerSchedules() {
	register(s, "PutScheduledUpdateGroupAction", putSchedule)
	register(s, "DeleteScheduledAction", func(r request, in *DeleteScheduledActionType) (*empty, error) {
		g, err := load[group](r, "group", in.AutoScalingGroupName)
		if err != nil || g == nil {
			return nil, err
		}
		delete(g.Schedules, in.ScheduledActionName)
		return nil, g.save(r)
	})
	register(s, "DescribeScheduledActions", describeSchedules)
}

func putSchedule(r request, in *PutScheduledUpdateGroupActionType) (*empty, error) {
	g, err := requireGroup(r, in.AutoScalingGroupName)
	if err != nil {
		return nil, err
	}
	if in.ScheduledActionName == "" || in.MinSize == nil && in.MaxSize == nil && in.DesiredCapacity == nil {
		return nil, invalid("ScheduledActionName and at least one capacity setting are required")
	}
	if in.StartTime == nil {
		in.StartTime = in.Time
	}
	if in.MinSize != nil && value(in.MinSize) < 0 || in.MaxSize != nil && value(in.MaxSize) < 0 ||
		in.DesiredCapacity != nil && value(in.DesiredCapacity) < 0 || in.MinSize != nil && in.MaxSize != nil && value(in.MinSize) > value(in.MaxSize) {
		return nil, invalid("Invalid scheduled capacity")
	}
	if in.StartTime != nil && in.EndTime != nil && !in.EndTime.After(in.StartTime.Time) {
		return nil, invalid("EndTime must be after StartTime")
	}
	var item schedule
	if err := copyFields(in, &item.ScheduledUpdateGroupAction); err != nil {
		return nil, err
	}
	item.ScheduledActionARN = g.Schedules[in.ScheduledActionName].ScheduledActionARN
	if item.ScheduledActionARN == "" {
		item.ScheduledActionARN = g.arn(r, "scheduledUpdateGroupAction", in.ScheduledActionName)
	}
	now := r.s.now()
	if item.Recurrence != "" {
		expression, err := item.cron()
		if err != nil {
			return nil, err
		}
		item.Next = expression.Next(now)
		if item.StartTime != nil && !item.StartTime.Before(now) {
			item.Next = item.StartTime.Time
		}
	} else {
		if item.StartTime == nil || item.StartTime.Before(now) {
			return nil, invalid("A future StartTime is required for a non-recurring scheduled action")
		}
		item.Next = item.StartTime.Time
	}
	if item.Next.IsZero() || item.EndTime != nil && !item.Next.Before(item.EndTime.Time) {
		return nil, invalid("There is no scheduled execution before EndTime")
	}
	g.Schedules[in.ScheduledActionName] = item
	return nil, g.save(r)
}

func (s schedule) cron() (cron.Schedule, error) {
	if len(strings.Fields(s.Recurrence)) != 5 {
		return nil, invalid("Recurrence must be a five-field cron expression")
	}
	zone := s.TimeZone
	if zone == "" {
		zone = "UTC"
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return nil, invalid("Invalid time zone %s", zone)
	}
	out, err := cron.ParseStandard("CRON_TZ=" + zone + " " + s.Recurrence)
	if err != nil {
		return nil, invalid("Invalid recurrence: %v", err)
	}
	return out, nil
}

func (g *group) runSchedules(r request) {
	if g.suspended("ScheduledActions") {
		return
	}
	now := r.s.now()
	names := keys(g.Schedules)
	slices.SortStableFunc(names, func(a, b string) int { return g.Schedules[a].Next.Compare(g.Schedules[b].Next) })
	for _, name := range names {
		action := g.Schedules[name]
		if action.Next.After(now) {
			continue
		}
		if action.EndTime == nil || action.Next.Before(action.EndTime.Time) {
			if err := g.capacity(action.MinSize, action.MaxSize, action.DesiredCapacity); err != nil {
				a := g.activity(r, "Executing scheduled action "+name, "The scheduled time was reached", "Failed")
				g.finishActivity(r, a.ActivityId, "Failed", err.Error())
			}
		}
		if action.Recurrence != "" {
			if expression, err := action.cron(); err == nil {
				action.Next = expression.Next(now)
				if !action.Next.IsZero() && (action.EndTime == nil || action.Next.Before(action.EndTime.Time)) {
					g.Schedules[name] = action
					continue
				}
			}
		}
		delete(g.Schedules, name)
	}
}

func describeSchedules(r request, in *DescribeScheduledActionsType) (*ScheduledActionsType, error) {
	groups, err := list[group](r, "group")
	if err != nil {
		return nil, err
	}
	var out []ScheduledUpdateGroupAction
	for _, g := range groups {
		if in.AutoScalingGroupName != "" && in.AutoScalingGroupName != g.AutoScalingGroupName {
			continue
		}
		for _, name := range keys(g.Schedules) {
			a := g.Schedules[name]
			if matches(in.ScheduledActionNames, name) && (in.StartTime == nil || !a.Next.Before(in.StartTime.Time)) &&
				(in.EndTime == nil || !a.Next.After(in.EndTime.Time)) {
				out = append(out, a.ScheduledUpdateGroupAction)
			}
		}
	}
	items, next, err := page(out, in.NextToken, in.MaxRecords)
	return &ScheduledActionsType{ScheduledUpdateGroupActions: items, NextToken: next}, err
}
