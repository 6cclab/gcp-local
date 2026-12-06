package providers

import "context"

func schedulerSchedule() Provider {
	p := operation{
		service: "scheduler", create: "CreateSchedule", read: "GetSchedule", update: "UpdateSchedule", remove: "DeleteSchedule",
		name: "Name", fields: "ActionAfterCompletion Description EndDate FlexibleTimeWindow GroupName KmsKeyArn ScheduleExpression ScheduleExpressionTimezone StartDate State Target",
		target: func(s State, props Object) Object {
			out := pick(props, "GroupName")
			out["Name"] = s.Name
			return out
		},
		result: func(_ context.Context, name string, _, out Object) State {
			return state(name, name, Object{"Arn": out["ScheduleArn"]})
		},
	}.provider()
	p.ReplaceOn = append(p.ReplaceOn, "GroupName")
	return p
}

func schedulerGroup() Provider {
	p := operation{
		service: "scheduler", create: "CreateScheduleGroup", read: "GetScheduleGroup", remove: "DeleteScheduleGroup",
		name: "Name",
		build: func(_ context.Context, name string, props Object) Object {
			in := Object{"Name": name}
			if props["Tags"] != nil {
				in["Tags"] = tagList(tags(props["Tags"]))
			}
			return in
		},
		result: func(_ context.Context, name string, _, out Object) State {
			return state(name, name, Object{"Arn": out["ScheduleGroupArn"]})
		},
	}.provider()
	p.ReplaceOn = []string{"Name"}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		err := syncTags(ctx, c, "scheduler", "TagResource", "UntagResource", Object{"ResourceArn": s.Attributes["Arn"]}, old, next, true)
		return s, err
	}
	read := p.Read
	p.Read = func(ctx context.Context, c Client, s State, props Object) (Object, error) {
		out, err := read(ctx, c, s, props)
		if err != nil {
			return nil, err
		}
		tagged, err := c.Call(ctx, "scheduler", "ListTagsForResource", Object{"ResourceArn": out["Arn"]})
		if err != nil {
			return nil, err
		}
		out["Tags"] = tagged["Tags"]
		return out, nil
	}
	create := p.Create
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil {
			return State{}, err
		}
		info, err := read(ctx, c, s, props)
		if err != nil {
			return State{}, err
		}
		return state(name, name, pick(info, "Arn CreationDate LastModificationDate State")), nil
	}
	return p
}
