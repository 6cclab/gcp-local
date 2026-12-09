package cloudwatch

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
)

type suppression struct {
	Mode  string
	Until time.Time
}

func suppressionAt(old suppression, now, changedAt time.Time, suppressorAlarm bool, leftAlarm time.Time, wait, extension time.Duration) suppression {
	if suppressorAlarm {
		return suppression{Mode: "Alarm"}
	}
	if !changedAt.IsZero() {
		old = suppression{"WaitPeriod", changedAt.Add(wait)}
	} else if old.Mode == "Alarm" {
		if leftAlarm.IsZero() {
			leftAlarm = now
		}
		old = suppression{"ExtensionPeriod", leftAlarm.Add(extension)}
	}
	if now.Before(old.Until) {
		return old
	}
	return suppression{}
}

func (s *Service) deliverComposite(ctx context.Context, db *sql.DB, region, name string, delivery *alarmDelivery) {
	s.alarmMu.Lock()
	a, found, err := getObject[alarmRecord](ctx, db, region, alarmKind, name)
	if err != nil || !found || a.Composite == nil {
		s.alarmMu.Unlock()
		return
	}
	c := a.Composite
	suppressor := c.ActionsSuppressor
	if arn, err := awslocal.ParseARN(suppressor); err == nil {
		suppressor = strings.TrimPrefix(arn.Resource, "alarm:")
	}
	if suppressor == "" {
		s.alarmMu.Unlock()
		s.deliver(ctx, db, region, delivery)
		return
	}
	dependency, exists, err := getObject[alarmRecord](ctx, db, region, alarmKind, suppressor)
	if err != nil {
		s.alarmMu.Unlock()
		return
	}
	var left time.Time
	inAlarm := false
	if exists {
		f := dependency.fields()
		inAlarm = f.StateValue == alarmState
		if dependency.LastAlarmExit != nil {
			left = dependency.LastAlarmExit.Time
		}
	}
	var changedAt time.Time
	if a.SuppressionTransition && c.StateTransitionedTimestamp != nil {
		changedAt = c.StateTransitionedTimestamp.Time
	}
	next := suppressionAt(a.Suppression, s.now(), changedAt, inAlarm, left,
		time.Duration(value(c.ActionsSuppressorWaitPeriod))*time.Second,
		time.Duration(value(c.ActionsSuppressorExtensionPeriod))*time.Second)
	pending := a.Pending
	if !value(c.ActionsEnabled) || next.Mode == "" {
		a.Pending = nil
	}
	modeChanged := next.Mode != a.Suppression.Mode
	if a.SuppressionTransition || next != a.Suppression || pending != a.Pending {
		a.SuppressionTransition = false
		a.Suppression = next
		c.ActionsSuppressedBy, c.ActionsSuppressedReason = next.Mode, ""
		if next.Mode != "" {
			c.ActionsSuppressedReason = "Actions suppressed by " + next.Mode + " for " + c.ActionsSuppressor
		}
		err = putObject(ctx, db, region, alarmKind, name, a)
	}
	s.alarmMu.Unlock()
	if err != nil || pending == nil || !value(c.ActionsEnabled) {
		return
	}
	if next.Mode == "" {
		s.deliver(ctx, db, region, pending)
	} else if !changedAt.IsZero() || modeChanged {
		for _, action := range pending.Actions {
			_ = s.history(ctx, db, region, a, "Action", c.ActionsSuppressedReason, map[string]string{"notificationResource": action, "actionsSuppressedBy": next.Mode})
		}
	}
}
