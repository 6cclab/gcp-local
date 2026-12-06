package identitycenter

import (
	"context"
	"maps"
	"strings"

	"github.com/google/uuid"
)

func directoryEntries(d *directory, kind string) map[string]fields {
	if kind == "User" {
		return d.Users
	}
	return d.Groups
}

func setAttribute(entry fields, path string, value any) {
	head, tail, nested := strings.Cut(path, ".")
	if head == "" {
		return
	}
	key := strings.ToUpper(head[:1]) + head[1:]
	for name := range entry {
		if strings.EqualFold(name, head) {
			key = name
			break
		}
	}
	if nested {
		child := obj(entry, key)
		if child == nil {
			child = fields{}
			entry[key] = map[string]any(child)
		}
		setAttribute(child, tail, value)
	} else if value == nil {
		delete(entry, key)
	} else {
		entry[key] = value
	}
}

func (s *Service) registerDirectory() {
	for _, kind := range []string{"User", "Group"} {
		idField := kind + "Id"
		nameField := "DisplayName"
		if kind == "User" {
			nameField = "UserName"
		}
		s.operation(s.store, "Create"+kind, true, func(_ context.Context, d *directory, i instance, in fields) (fields, error) {
			name := str(in, nameField)
			if name == "" {
				return nil, invalid()
			}
			entries := directoryEntries(d, kind)
			for _, e := range entries {
				if strings.EqualFold(str(e, nameField), name) {
					return nil, conflict()
				}
			}
			id := uuid.NewString()
			e := maps.Clone(in)
			e[idField] = id
			entries[id] = e
			return fields{idField: id, "IdentityStoreId": i.store}, nil
		})
		s.operation(s.store, "Describe"+kind, false, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
			e := directoryEntries(d, kind)[str(in, idField)]
			if e == nil {
				return nil, notFound()
			}
			return e, nil
		})
		s.operation(s.store, "Update"+kind, true, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
			id := str(in, idField)
			entries := directoryEntries(d, kind)
			e := entries[id]
			if e == nil {
				return nil, notFound()
			}
			for _, raw := range array(in, "Operations") {
				op, ok := raw.(map[string]any)
				if !ok {
					return nil, invalid()
				}
				path := str(op, "AttributePath")
				top, _, _ := strings.Cut(path, ".")
				if top == "" || strings.EqualFold(top, idField) || strings.EqualFold(top, "IdentityStoreId") {
					return nil, invalid()
				}
				setAttribute(e, path, op["AttributeValue"])
			}
			name := str(e, nameField)
			if name == "" {
				return nil, invalid()
			}
			for other, value := range entries {
				if other != id && strings.EqualFold(str(value, nameField), name) {
					return nil, conflict()
				}
			}
			return nil, nil
		})
		s.operation(s.store, "Delete"+kind, true, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
			id := str(in, idField)
			entries := directoryEntries(d, kind)
			if entries[id] == nil {
				return nil, notFound()
			}
			for _, a := range d.Assignments {
				if a.PrincipalId == id {
					return nil, conflict()
				}
			}
			for mid, m := range d.Memberships {
				if str(m, "GroupId") == id || str(obj(m, "MemberId"), "UserId") == id {
					delete(d.Memberships, mid)
				}
			}
			delete(entries, id)
			return nil, nil
		})
		s.operation(s.store, "List"+kind+"s", false, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
			entries := directoryEntries(d, kind)
			items := []fields{}
			for _, id := range keys(entries) {
				e := entries[id]
				if matchesFilters(e, array(in, "Filters")) {
					items = append(items, e)
				}
			}
			return page(in, kind+"s", items)
		})
		s.operation(s.store, "Get"+kind+"Id", false, func(_ context.Context, d *directory, i instance, in fields) (fields, error) {
			alternate := obj(in, "AlternateIdentifier")
			unique := obj(alternate, "UniqueAttribute")
			for id, e := range directoryEntries(d, kind) {
				if unique != nil && matchesAttribute(e, str(unique, "AttributePath"), unique["AttributeValue"]) {
					return fields{idField: id, "IdentityStoreId": i.store}, nil
				}
				if external := obj(alternate, "ExternalId"); external != nil {
					for _, raw := range array(e, "ExternalIds") {
						if value, ok := raw.(map[string]any); ok && str(value, "Id") == str(external, "Id") && str(value, "Issuer") == str(external, "Issuer") {
							return fields{idField: id, "IdentityStoreId": i.store}, nil
						}
					}
				}
			}
			return nil, notFound()
		})
	}
	s.registerMemberships()
}

func matchesAttribute(entry fields, path string, value any) bool {
	expected, ok := value.(string)
	if !ok {
		return false
	}
	for key := range entry {
		if strings.EqualFold(key, path) {
			return strings.EqualFold(str(entry, key), expected)
		}
	}
	return false
}

func matchesFilters(entry fields, filters []any) bool {
	for _, raw := range filters {
		f, ok := raw.(map[string]any)
		if !ok || !matchesAttribute(entry, str(f, "AttributePath"), f["AttributeValue"]) {
			return false
		}
	}
	return true
}

func membership(d *directory, group, user string) string {
	for id, m := range d.Memberships {
		if str(m, "GroupId") == group && str(obj(m, "MemberId"), "UserId") == user {
			return id
		}
	}
	return ""
}

func (s *Service) registerMemberships() {
	s.operation(s.store, "CreateGroupMembership", true, func(_ context.Context, d *directory, i instance, in fields) (fields, error) {
		group, user := str(in, "GroupId"), str(obj(in, "MemberId"), "UserId")
		if d.Groups[group] == nil || d.Users[user] == nil {
			return nil, notFound()
		}
		if membership(d, group, user) != "" {
			return nil, conflict()
		}
		id := uuid.NewString()
		d.Memberships[id] = fields{"MembershipId": id, "GroupId": group, "MemberId": in["MemberId"], "IdentityStoreId": i.store}
		return fields{"MembershipId": id, "IdentityStoreId": i.store}, nil
	})
	s.operation(s.store, "GetGroupMembershipId", false, func(_ context.Context, d *directory, i instance, in fields) (fields, error) {
		id := membership(d, str(in, "GroupId"), str(obj(in, "MemberId"), "UserId"))
		if id == "" {
			return nil, notFound()
		}
		return fields{"MembershipId": id, "IdentityStoreId": i.store}, nil
	})
	s.operation(s.store, "DescribeGroupMembership", false, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
		m := d.Memberships[str(in, "MembershipId")]
		if m == nil {
			return nil, notFound()
		}
		return m, nil
	})
	s.operation(s.store, "DeleteGroupMembership", true, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
		id := str(in, "MembershipId")
		if d.Memberships[id] == nil {
			return nil, notFound()
		}
		delete(d.Memberships, id)
		return nil, nil
	})
	for _, name := range []string{"ListGroupMemberships", "ListGroupMembershipsForMember"} {
		s.operation(s.store, name, false, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
			items := []fields{}
			group, user := str(in, "GroupId"), str(obj(in, "MemberId"), "UserId")
			if name == "ListGroupMemberships" && d.Groups[group] == nil || name == "ListGroupMembershipsForMember" && d.Users[user] == nil {
				return nil, notFound()
			}
			for _, id := range keys(d.Memberships) {
				m := d.Memberships[id]
				if group == str(m, "GroupId") || user == str(obj(m, "MemberId"), "UserId") {
					items = append(items, m)
				}
			}
			return page(in, "GroupMemberships", items)
		})
	}
	s.operation(s.store, "IsMemberInGroups", false, func(_ context.Context, d *directory, _ instance, in fields) (fields, error) {
		user := str(obj(in, "MemberId"), "UserId")
		if d.Users[user] == nil {
			return nil, notFound()
		}
		results := []fields{}
		for _, raw := range array(in, "GroupIds") {
			group, ok := raw.(string)
			if !ok {
				return nil, invalid()
			}
			results = append(results, fields{"GroupId": group, "MemberId": in["MemberId"], "MembershipExists": membership(d, group, user) != ""})
		}
		return fields{"Results": results}, nil
	})
}
