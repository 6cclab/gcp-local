package providers

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func logGroup() Provider {
	retention := func(ctx context.Context, c Client, name string, old, p Object) error {
		in := Object{"LogGroupName": name}
		op := "PutRetentionPolicy"
		if v, ok := p["RetentionInDays"]; ok {
			in["RetentionInDays"] = v
		} else if old["RetentionInDays"] != nil {
			op = "DeleteRetentionPolicy"
		} else {
			return nil
		}
		_, err := c.Call(ctx, "logs", op, in)
		return err
	}
	return Provider{NameProperty: "LogGroupName", ReplaceOn: []string{"LogGroupName", "LogGroupClass"},
		Create: func(ctx context.Context, c Client, name string, p Object) (State, error) {
			in := pick(p, "KmsKeyId LogGroupClass DeletionProtectionEnabled")
			in["LogGroupName"], in["Tags"] = name, tags(p["Tags"])
			if _, err := c.Call(ctx, "logs", "CreateLogGroup", in); err != nil {
				return State{}, err
			}
			s := state(name, name, Object{"Arn": arn(ctx, "logs", "log-group:"+name+":*"), "LogGroupArn": arn(ctx, "logs", "log-group:"+name)})
			return s, retention(ctx, c, name, nil, p)
		},
		Read: func(ctx context.Context, c Client, s State, _ Object) (Object, error) {
			out, err := c.Call(ctx, "logs", "DescribeLogGroups", Object{"LogGroupNamePrefix": s.Name})
			if err != nil {
				return nil, err
			}
			items, _ := out["logGroups"].([]any)
			for _, item := range items {
				if m, ok := item.(Object); ok && str(m, "logGroupName") == s.Name {
					fields := Object{}
					for _, key := range strings.Fields("LogGroupName RetentionInDays KmsKeyId LogGroupClass DeletionProtectionEnabled") {
						lower := strings.ToLower(key[:1]) + key[1:]
						if value, ok := m[lower]; ok {
							fields[key] = value
						}
					}
					return fields, nil
				}
			}
			return nil, protocol.NotFound("ResourceNotFoundException", "Log group %s does not exist", s.Name)
		},
		Update: func(ctx context.Context, c Client, s State, old, p Object) (State, error) {
			if err := syncTags(ctx, c, "logs", "TagResource", "UntagResource", Object{"ResourceArn": s.Attributes["LogGroupArn"]}, old, p, false); err != nil {
				return s, err
			}
			if !equal(old["DeletionProtectionEnabled"], p["DeletionProtectionEnabled"]) {
				if _, err := c.Call(ctx, "logs", "PutLogGroupDeletionProtection", Object{"LogGroupIdentifier": s.Name, "DeletionProtectionEnabled": p["DeletionProtectionEnabled"]}); err != nil {
					return s, err
				}
			}
			if !equal(old["KmsKeyId"], p["KmsKeyId"]) {
				in := Object{"LogGroupName": s.Name}
				op := "DisassociateKmsKey"
				if v, ok := p["KmsKeyId"]; ok {
					op = "AssociateKmsKey"
					in["KmsKeyId"] = v
				}
				if _, err := c.Call(ctx, "logs", op, in); err != nil {
					return s, err
				}
			}
			return s, retention(ctx, c, s.Name, old, p)
		},
		Delete: func(ctx context.Context, c Client, s State, _ Object) error {
			_, err := c.Call(ctx, "logs", "DeleteLogGroup", Object{"LogGroupName": s.Name})
			return err
		},
	}
}

func logStream() Provider {
	return operation{service: "logs", create: "CreateLogStream", read: "DescribeLogStreams", remove: "DeleteLogStream", name: "LogStreamName", fields: "LogGroupName",
		target: func(s State, p Object) Object {
			return Object{"LogGroupName": p["LogGroupName"], "LogStreamName": s.Name, "LogStreamNamePrefix": s.Name}
		},
	}.provider()
}

func logFilter(kind string) Provider {
	p := operation{service: "logs", create: "Put" + kind + "Filter", read: "Describe" + kind + "Filters", update: "Put" + kind + "Filter", remove: "Delete" + kind + "Filter",
		name: "FilterName", fields: "LogGroupName FilterPattern DestinationArn Distribution RoleArn MetricTransformations ApplyOnTransformedLogs FieldSelectionCriteria EmitSystemFields EmitSystemFieldDimensions",
		target: func(s State, p Object) Object {
			return Object{"LogGroupName": p["LogGroupName"], "FilterName": s.Name, "FilterNamePrefix": s.Name}
		},
	}.provider()
	p.ReplaceOn = []string{"FilterName", "LogGroupName"}
	return p
}

func alarm(composite bool) Provider {
	op, field := "PutMetricAlarm", "MetricAlarms"
	if composite {
		op, field = "PutCompositeAlarm", "CompositeAlarms"
	}
	fields := "ActionsEnabled AlarmActions AlarmDescription ComparisonOperator DatapointsToAlarm Dimensions EvaluateLowSampleCountPercentile EvaluationPeriods ExtendedStatistic InsufficientDataActions MetricName Metrics Namespace OKActions Period Statistic Tags Threshold ThresholdMetricId TreatMissingData Unit AlarmRule ActionsSuppressor ActionsSuppressorExtensionPeriod ActionsSuppressorWaitPeriod WarmUpConfiguration EvaluationWindow EvaluationInterval EvaluationCriteria ActionConfiguration"
	p := operation{service: "monitoring", create: op, read: "DescribeAlarms", update: op, remove: "DeleteAlarms", name: "AlarmName", fields: fields,
		target: func(s State, _ Object) Object {
			return Object{"AlarmNames": []string{s.Name}, "AlarmTypes": []string{strings.TrimSuffix(field, "s")}}
		},
		result: func(ctx context.Context, name string, _, _ Object) State {
			return state(name, name, Object{"Arn": arn(ctx, "cloudwatch", "alarm:"+name)})
		},
		readResult: func(out, _ Object) Object { v, _ := nested(out, field+".0").(Object); return v },
	}.provider()
	return p
}

func dashboard() Provider {
	p := operation{service: "monitoring", create: "PutDashboard", read: "GetDashboard", update: "PutDashboard", remove: "DeleteDashboards", name: "DashboardName",
		build: func(_ context.Context, name string, p Object) Object {
			return Object{"DashboardName": name, "DashboardBody": jsonText(p["DashboardBody"])}
		},
		result: func(ctx context.Context, name string, _, _ Object) State {
			return state(name, name, Object{"DashboardArn": "arn:aws:cloudwatch::" + protocol.CallerFrom(ctx).Account + ":dashboard/" + name})
		},
	}.provider()
	p.Delete = func(ctx context.Context, c Client, s State, _ Object) error {
		_, err := c.Call(ctx, "monitoring", "DeleteDashboards", Object{"DashboardNames": []string{s.Name}})
		return err
	}
	return p
}

func eventRule() Provider {
	p := operation{service: "events", create: "PutRule", read: "DescribeRule", update: "PutRule", remove: "DeleteRule", name: "Name",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "EventBusName ScheduleExpression State Description RoleArn Tags")
			in["Name"] = name
			if v, ok := p["EventPattern"]; ok {
				in["EventPattern"] = jsonText(v)
			}
			return in
		},
		target: func(s State, p Object) Object { return Object{"Name": s.Name, "EventBusName": p["EventBusName"]} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, name, Object{"Arn": out["RuleArn"], "RuleName": name})
		},
	}.provider()
	targets := func(ctx context.Context, c Client, s State, p Object, remove bool) error {
		list, _ := p["Targets"].([]any)
		if len(list) == 0 {
			return nil
		}
		in := Object{"Rule": s.Name, "EventBusName": p["EventBusName"]}
		op := "PutTargets"
		if remove {
			op = "RemoveTargets"
			ids := make([]string, 0, len(list))
			for _, v := range list {
				if item, ok := v.(Object); ok {
					ids = append(ids, str(item, "Id"))
				}
			}
			in["Ids"] = ids
		} else {
			in["Targets"] = list
		}
		_, err := c.Call(ctx, "events", op, in)
		return err
	}
	create, update, deleteResource := p.Create, p.Update, p.Delete
	p.ReplaceOn = []string{"Name", "EventBusName"}
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		return s, targets(ctx, c, s, props, false)
	}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		s, err := update(ctx, c, s, old, props)
		if err != nil {
			return s, err
		}
		if err := targets(ctx, c, s, old, true); err != nil {
			return s, err
		}
		return s, targets(ctx, c, s, props, false)
	}
	p.Delete = func(ctx context.Context, c Client, s State, props Object) error {
		if err := targets(ctx, c, s, props, true); err != nil {
			return err
		}
		return deleteResource(ctx, c, s, props)
	}
	return p
}
