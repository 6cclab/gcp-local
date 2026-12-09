package identitycenter

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/iam/policy"

	"github.com/google/uuid"
)

type permissionSet struct {
	Boundary                                                         fields
	Name, PermissionSetArn, Description, RelayState, SessionDuration string
	CreatedDate                                                      float64
	Inline                                                           string
	Managed, Customer                                                map[string]fields
	Tags                                                             map[string]string
}

func (p *permissionSet) summary() fields {
	return fields{"Name": p.Name, "PermissionSetArn": p.PermissionSetArn, "Description": p.Description,
		"RelayState": p.RelayState, "SessionDuration": p.SessionDuration, "CreatedDate": p.CreatedDate}
}

var (
	permissionSetName = regexp.MustCompile(`^[A-Za-z0-9_+=,.@-]{1,32}$`)
	durationPattern   = regexp.MustCompile(`^PT([0-9]+H)?([0-9]+M)?([0-9]+S)?$`)
)

func duration(value string) int {
	m := durationPattern.FindStringSubmatch(value)
	if m == nil {
		return 0
	}
	total := 0
	for i, unit := range []int{3600, 60, 1} {
		v := m[i+1]
		if v != "" {
			n, err := strconv.Atoi(v[:len(v)-1])
			if err != nil || n > 43200 {
				return 0
			}
			total += n * unit
		}
	}
	if total < 3600 || total > 43200 {
		return 0
	}
	return total
}

func instanceOutput(i instance, st *directory) fields {
	return fields{"InstanceArn": i.arn, "IdentityStoreId": i.store, "OwnerAccountId": i.owner,
		"Name": "aws-local", "Status": "ACTIVE", "CreatedDate": st.CreatedDate}
}

func (s *Service) registerPermissionSets() {
	s.operation(s.admin, "ListInstances", true, func(_ context.Context, d *directory, i instance, in fields) (fields, error) {
		return page(in, "Instances", []fields{instanceOutput(i, d)})
	})
	s.operation(s.admin, "DescribeInstance", false, func(_ context.Context, d *directory, i instance, _ fields) (fields, error) {
		return instanceOutput(i, d), nil
	})
	s.operation(s.admin, "CreatePermissionSet", true, func(_ context.Context, d *directory, i instance, in fields) (fields, error) {
		name := str(in, "Name")
		if !permissionSetName.MatchString(name) {
			return nil, invalid()
		}
		for _, ps := range d.PermissionSets {
			if ps.Name == name {
				return nil, conflict()
			}
		}
		id := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		arn := strings.Replace(i.arn, ":instance/", ":permissionSet/", 1) + "/ps-" + id
		p := &permissionSet{Name: name, PermissionSetArn: arn, SessionDuration: "PT1H", CreatedDate: float64(s.now().UnixMilli()) / 1000,
			Managed: map[string]fields{}, Customer: map[string]fields{}, Tags: map[string]string{}}
		if err := updatePermissionSet(p, in); err != nil {
			return nil, err
		}
		if err := putTags(p, in); err != nil {
			return nil, err
		}
		d.PermissionSets[arn] = p
		return fields{"PermissionSet": p.summary()}, nil
	})
	s.operation(s.admin, "ListPermissionSets", false, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
		return page(in, "PermissionSets", keys(d.PermissionSets))
	})
	s.withPermissionSet("DescribePermissionSet", false, func(_ context.Context, _ *directory, _ instance, _ fields, p *permissionSet) (fields, error) {
		return fields{"PermissionSet": p.summary()}, nil
	})
	s.withPermissionSet("UpdatePermissionSet", true, func(_ context.Context, _ *directory, _ instance, in fields, p *permissionSet) (fields, error) {
		return nil, updatePermissionSet(p, in)
	})
	s.withPermissionSet("DeletePermissionSet", true, func(_ context.Context, d *directory, _ instance, _ fields, p *permissionSet) (fields, error) {
		for _, a := range d.Assignments {
			if a.PermissionSetArn == p.PermissionSetArn {
				return nil, conflict()
			}
		}
		delete(d.PermissionSets, p.PermissionSetArn)
		return nil, nil
	})
	s.registerPermissionPolicies()
	for _, op := range []string{"TagResource", "UntagResource", "ListTagsForResource"} {
		s.operation(s.admin, op, op != "ListTagsForResource", func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
			p := d.PermissionSets[str(in, "ResourceArn")]
			if p == nil {
				return nil, notFound()
			}
			switch op {
			case "TagResource":
				return nil, putTags(p, in)
			case "UntagResource":
				for _, key := range array(in, "TagKeys") {
					if name, ok := key.(string); ok {
						delete(p.Tags, name)
					}
				}
				return nil, nil
			default:
				items := []fields{}
				for _, key := range keys(p.Tags) {
					items = append(items, fields{"Key": key, "Value": p.Tags[key]})
				}
				return page(in, "Tags", items)
			}
		})
	}
}

func updatePermissionSet(p *permissionSet, in fields) error {
	if value, ok := in["SessionDuration"].(string); ok {
		if duration(value) == 0 {
			return invalid()
		}
		p.SessionDuration = value
	}
	if value, ok := in["RelayState"].(string); ok {
		p.RelayState = value
	}
	if value, ok := in["Description"].(string); ok {
		p.Description = value
	}
	return nil
}

func putTags(p *permissionSet, in fields) error {
	for _, raw := range array(in, "Tags") {
		tag, ok := raw.(map[string]any)
		if !ok || str(tag, "Key") == "" {
			return invalid()
		}
		p.Tags[str(tag, "Key")] = str(tag, "Value")
	}
	if len(p.Tags) > 50 {
		return invalid()
	}
	return nil
}

func (s *Service) withPermissionSet(name string, write bool, handler func(context.Context, *directory, instance, fields, *permissionSet) (fields, error)) {
	s.operation(s.admin, name, write, func(ctx context.Context, d *directory, i instance, in fields) (fields, error) {
		p := d.PermissionSets[str(in, "PermissionSetArn")]
		if p == nil {
			return nil, notFound()
		}
		return handler(ctx, d, i, in, p)
	})
}

func (s *Service) registerPermissionPolicies() {
	for _, op := range []string{"PutInlinePolicyToPermissionSet", "GetInlinePolicyForPermissionSet", "DeleteInlinePolicyFromPermissionSet"} {
		s.withPermissionSet(op, op != "GetInlinePolicyForPermissionSet", func(_ context.Context, _ *directory, _ instance, in fields, p *permissionSet) (fields, error) {
			switch op {
			case "PutInlinePolicyToPermissionSet":
				raw := str(in, "InlinePolicy")
				if _, err := policy.Parse(raw); err != nil {
					return nil, invalid()
				}
				p.Inline = raw
			case "DeleteInlinePolicyFromPermissionSet":
				p.Inline = ""
			default:
				return fields{"InlinePolicy": p.Inline}, nil
			}
			return nil, nil
		})
	}
	for _, op := range []string{"AttachManagedPolicyToPermissionSet", "DetachManagedPolicyFromPermissionSet", "ListManagedPoliciesInPermissionSet"} {
		s.withPermissionSet(op, op != "ListManagedPoliciesInPermissionSet", func(_ context.Context, _ *directory, _ instance, in fields, p *permissionSet) (fields, error) {
			arn := str(in, "ManagedPolicyArn")
			switch op {
			case "AttachManagedPolicyToPermissionSet":
				if !strings.HasPrefix(arn, "arn:aws:iam::aws:policy/") {
					return nil, invalid()
				}
				p.Managed[arn] = fields{"Arn": arn, "Name": arn[strings.LastIndex(arn, "/")+1:]}
			case "DetachManagedPolicyFromPermissionSet":
				if p.Managed[arn] == nil {
					return nil, notFound()
				}
				delete(p.Managed, arn)
			default:
				items := []fields{}
				for _, arn := range keys(p.Managed) {
					items = append(items, p.Managed[arn])
				}
				return page(in, "AttachedManagedPolicies", items)
			}
			return nil, nil
		})
	}
	for _, op := range []string{"AttachCustomerManagedPolicyReferenceToPermissionSet", "DetachCustomerManagedPolicyReferenceFromPermissionSet", "ListCustomerManagedPolicyReferencesInPermissionSet"} {
		s.withPermissionSet(op, op != "ListCustomerManagedPolicyReferencesInPermissionSet", func(_ context.Context, _ *directory, _ instance, in fields, p *permissionSet) (fields, error) {
			ref := obj(in, "CustomerManagedPolicyReference")
			path, name := str(ref, "Path"), str(ref, "Name")
			if path == "" {
				path = "/"
			}
			switch op {
			case "AttachCustomerManagedPolicyReferenceToPermissionSet":
				if name == "" || !strings.HasPrefix(path, "/") || !strings.HasSuffix(path, "/") {
					return nil, invalid()
				}
				p.Customer[path+name] = fields{"Path": path, "Name": name}
			case "DetachCustomerManagedPolicyReferenceFromPermissionSet":
				if p.Customer[path+name] == nil {
					return nil, notFound()
				}
				delete(p.Customer, path+name)
			default:
				items := []fields{}
				for _, key := range keys(p.Customer) {
					items = append(items, p.Customer[key])
				}
				return page(in, "CustomerManagedPolicyReferences", items)
			}
			return nil, nil
		})
	}
	for _, op := range []string{"PutPermissionsBoundaryToPermissionSet", "GetPermissionsBoundaryForPermissionSet", "DeletePermissionsBoundaryFromPermissionSet"} {
		s.withPermissionSet(op, op != "GetPermissionsBoundaryForPermissionSet", func(_ context.Context, _ *directory, _ instance, in fields, p *permissionSet) (fields, error) {
			switch op {
			case "PutPermissionsBoundaryToPermissionSet":
				boundary := obj(in, "PermissionsBoundary")
				arn, ref := str(boundary, "ManagedPolicyArn"), obj(boundary, "CustomerManagedPolicyReference")
				if (arn == "") == (ref == nil) || arn != "" && !strings.HasPrefix(arn, "arn:aws:iam::aws:policy/") ||
					ref != nil && str(ref, "Name") == "" {
					return nil, invalid()
				}
				p.Boundary = boundary
			case "DeletePermissionsBoundaryFromPermissionSet":
				p.Boundary = nil
			default:
				if p.Boundary == nil {
					return nil, notFound()
				}
				return fields{"PermissionsBoundary": p.Boundary}, nil
			}
			return nil, nil
		})
	}
}
