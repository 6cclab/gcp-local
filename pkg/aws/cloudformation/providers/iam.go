package providers

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func iamPrincipal(kind string) Provider {
	key := kind + "Name"
	ops := operation{service: "iam", create: "Create" + kind, read: "Get" + kind, remove: "Delete" + kind, name: key,
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "Path Description MaxSessionDuration PermissionsBoundary Tags")
			in[key] = name
			if v, ok := p["AssumeRolePolicyDocument"]; ok {
				in["AssumeRolePolicyDocument"] = jsonText(v)
			}
			return in
		},
		result: func(_ context.Context, name string, _ Object, out Object) State {
			attrs := Object{"Arn": nested(out, kind+".Arn")}
			id := kind + "Id"
			if v := nested(out, kind+"."+id); v != nil {
				attrs[id] = v
			}
			return state(name, name, attrs)
		},
		readResult: func(out, _ Object) Object { v, _ := out[kind].(Object); return v },
	}
	p := ops.provider()
	baseCreate, baseDelete := p.Create, p.Delete
	extras := func(ctx context.Context, c Client, name string, props Object, remove bool) error {
		inline, attached := "Put", "Attach"
		if remove {
			inline, attached = "Delete", "Detach"
		}
		if list, ok := props["Policies"].([]any); ok {
			for _, item := range list {
				pol, _ := item.(Object)
				in := Object{key: name, "PolicyName": pol["PolicyName"]}
				if !remove {
					in["PolicyDocument"] = jsonText(pol["PolicyDocument"])
				}
				if _, err := c.Call(ctx, "iam", inline+kind+"Policy", in); err != nil {
					return err
				}
			}
		}
		if list, ok := props["ManagedPolicyArns"].([]any); ok {
			for _, ref := range list {
				if _, err := c.Call(ctx, "iam", attached+kind+"Policy", Object{key: name, "PolicyArn": ref}); err != nil {
					return err
				}
			}
		}
		if kind == "User" {
			if list, ok := props["Groups"].([]any); ok {
				for _, ref := range list {
					op := "AddUserToGroup"
					if remove {
						op = "RemoveUserFromGroup"
					}
					if _, err := c.Call(ctx, "iam", op, Object{"UserName": name, "GroupName": ref}); err != nil {
						return err
					}
				}
			}
			if login, ok := props["LoginProfile"].(Object); ok {
				in := pick(login, "Password PasswordResetRequired")
				in["UserName"] = name
				op := "CreateLoginProfile"
				if remove {
					op = "DeleteLoginProfile"
				}
				if _, err := c.Call(ctx, "iam", op, in); err != nil {
					return err
				}
			}
		}
		if kind == "InstanceProfile" {
			if list, ok := props["Roles"].([]any); ok {
				for _, ref := range list {
					op := "AddRoleToInstanceProfile"
					if remove {
						op = "RemoveRoleFromInstanceProfile"
					}
					if _, err := c.Call(ctx, "iam", op, Object{key: name, "RoleName": ref}); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := baseCreate(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		return s, extras(ctx, c, name, props, false)
	}
	p.Delete = func(ctx context.Context, c Client, s State, props Object) error {
		if err := extras(ctx, c, s.Name, props, true); err != nil {
			return err
		}
		return baseDelete(ctx, c, s, props)
	}
	p.ReplaceOn = []string{key}
	if kind == "Role" || kind == "InstanceProfile" {
		p.ReplaceOn = append(p.ReplaceOn, "Path")
	}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		if err := extras(ctx, c, s.Name, old, true); err != nil {
			return s, err
		}
		if kind == "Role" {
			in := pick(props, "Description MaxSessionDuration")
			in[key] = s.Name
			if len(in) > 1 {
				if _, err := c.Call(ctx, "iam", "UpdateRole", in); err != nil {
					return s, err
				}
			}
			if doc, ok := props["AssumeRolePolicyDocument"]; ok {
				if _, err := c.Call(ctx, "iam", "UpdateAssumeRolePolicy", Object{key: s.Name, "PolicyDocument": jsonText(doc)}); err != nil {
					return s, err
				}
			}
		}
		if kind == "User" || kind == "Group" {
			if v, ok := props["Path"]; ok {
				if _, err := c.Call(ctx, "iam", "Update"+kind, Object{key: s.Name, "NewPath": v}); err != nil {
					return s, err
				}
			}
		}
		if kind != "Group" {
			if err := syncTags(ctx, c, "iam", "Tag"+kind, "Untag"+kind, Object{key: s.Name}, old, props, true); err != nil {
				return s, err
			}
		}
		if kind == "User" || kind == "Role" {
			if !equal(old["PermissionsBoundary"], props["PermissionsBoundary"]) {
				op := "Delete" + kind + "PermissionsBoundary"
				in := Object{key: s.Name}
				if boundary, ok := props["PermissionsBoundary"]; ok {
					op = "Put" + kind + "PermissionsBoundary"
					in["PermissionsBoundary"] = boundary
				}
				if _, err := c.Call(ctx, "iam", op, in); err != nil {
					return s, err
				}
			}
		}
		return s, extras(ctx, c, s.Name, props, false)
	}
	return p
}

func iamPolicy() Provider {
	apply := func(ctx context.Context, c Client, name string, p Object, remove bool) error {
		for _, group := range []string{"Roles", "Users", "Groups"} {
			kind := strings.TrimSuffix(group, "s")
			list, _ := p[group].([]any)
			for _, principal := range list {
				op := "Put" + kind + "Policy"
				in := Object{kind + "Name": principal, "PolicyName": name}
				if remove {
					op = "Delete" + kind + "Policy"
				} else {
					in["PolicyDocument"] = jsonText(p["PolicyDocument"])
				}
				if _, err := c.Call(ctx, "iam", op, in); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return Provider{NameProperty: "PolicyName",
		Create: func(ctx context.Context, c Client, name string, p Object) (State, error) {
			return state(name, name, Object{"Id": name}), apply(ctx, c, name, p, false)
		},
		Read: func(ctx context.Context, c Client, s State, p Object) (Object, error) {
			for _, group := range []string{"Roles", "Users", "Groups"} {
				principals, _ := p[group].([]any)
				if len(principals) == 0 {
					continue
				}
				kind := strings.TrimSuffix(group, "s")
				return c.Call(ctx, "iam", "Get"+kind+"Policy", Object{kind + "Name": principals[0], "PolicyName": s.Name})
			}
			return nil, protocol.NotFound("NoSuchEntity", "Policy %s has no attached principals", s.Name)
		},
		Update: func(ctx context.Context, c Client, s State, old, p Object) (State, error) {
			if err := apply(ctx, c, s.Name, old, true); err != nil {
				return s, err
			}
			return s, apply(ctx, c, s.Name, p, false)
		}, ReplaceOn: []string{"PolicyName"},
		Delete: func(ctx context.Context, c Client, s State, p Object) error { return apply(ctx, c, s.Name, p, true) },
	}
}

func managedPolicy() Provider {
	p := operation{service: "iam", create: "CreatePolicy", read: "GetPolicy", remove: "DeletePolicy", name: "ManagedPolicyName",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "Description Path")
			in["PolicyName"] = name
			in["PolicyDocument"] = jsonText(p["PolicyDocument"])
			return in
		},
		target: func(s State, _ Object) Object { return Object{"PolicyArn": s.Ref} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			policy, _ := out["Policy"].(Object)
			attrs := pick(policy, "PolicyId DefaultVersionId AttachmentCount PermissionsBoundaryUsageCount IsAttachable CreateDate UpdateDate")
			attrs["PolicyArn"] = policy["Arn"]
			return state(name, str(out, "Policy.Arn"), attrs)
		},
	}.provider()
	baseCreate, baseDelete := p.Create, p.Delete
	attach := func(ctx context.Context, c Client, s State, p Object, op string) error {
		for _, key := range []string{"Roles", "Users", "Groups"} {
			kind := strings.TrimSuffix(key, "s")
			list, _ := p[key].([]any)
			for _, name := range list {
				if _, err := c.Call(ctx, "iam", op+kind+"Policy", Object{kind + "Name": name, "PolicyArn": s.Ref}); err != nil {
					return err
				}
			}
		}
		return nil
	}
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := baseCreate(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		return s, attach(ctx, c, s, props, "Attach")
	}
	p.ReplaceOn = []string{"ManagedPolicyName", "Description", "Path"}
	p.Update = func(ctx context.Context, c Client, s State, old, props Object) (State, error) {
		if err := attach(ctx, c, s, old, "Detach"); err != nil {
			return s, err
		}
		if _, err := c.Call(ctx, "iam", "CreatePolicyVersion", Object{"PolicyArn": s.Ref, "PolicyDocument": jsonText(props["PolicyDocument"]), "SetAsDefault": true}); err != nil {
			return s, err
		}
		return s, attach(ctx, c, s, props, "Attach")
	}
	p.Delete = func(ctx context.Context, c Client, s State, props Object) error {
		if err := attach(ctx, c, s, props, "Detach"); err != nil {
			return err
		}
		out, err := c.Call(ctx, "iam", "ListPolicyVersions", Object{"PolicyArn": s.Ref})
		if err != nil {
			return err
		}
		if versions, ok := out["Versions"].([]any); ok {
			for _, v := range versions {
				if row, ok := v.(Object); ok && row["IsDefaultVersion"] != true {
					if _, err := c.Call(ctx, "iam", "DeletePolicyVersion", Object{"PolicyArn": s.Ref, "VersionId": row["VersionId"]}); err != nil {
						return err
					}
				}
			}
		}
		return baseDelete(ctx, c, s, props)
	}
	return p
}

func accessKey() Provider {
	p := operation{service: "iam", create: "CreateAccessKey", remove: "DeleteAccessKey", fields: "UserName",
		target: func(s State, p Object) Object { return Object{"UserName": p["UserName"], "AccessKeyId": s.Ref} },
		result: func(_ context.Context, name string, _ Object, out Object) State {
			return state(name, str(out, "AccessKey.AccessKeyId"), Object{"SecretAccessKey": nested(out, "AccessKey.SecretAccessKey")})
		},
	}.provider()
	create := p.Create
	p.ReplaceOn = []string{"UserName", "Serial"}
	p.Read = func(ctx context.Context, c Client, s State, props Object) (Object, error) {
		out, err := c.Call(ctx, "iam", "ListAccessKeys", Object{"UserName": props["UserName"]})
		if err != nil {
			return nil, err
		}
		list, _ := out["AccessKeyMetadata"].([]any)
		for _, item := range list {
			if key, ok := item.(Object); ok && key["AccessKeyId"] == s.Ref {
				return key, nil
			}
		}
		return nil, protocol.NotFound("NoSuchEntity", "Access key %s does not exist", s.Ref)
	}
	p.Update = func(ctx context.Context, c Client, s State, _, props Object) (State, error) {
		status := props["Status"]
		if status == nil {
			status = "Active"
		}
		_, err := c.Call(ctx, "iam", "UpdateAccessKey", Object{"UserName": props["UserName"], "AccessKeyId": s.Ref, "Status": status})
		return s, err
	}
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil || props["Status"] == nil {
			return s, err
		}
		return p.Update(ctx, c, s, nil, props)
	}
	return p
}
