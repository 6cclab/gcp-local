package elasticache

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/containers/cacheserver"
)

func aclGroups(r *resource) []string {
	if id := r.Spec.str("UserGroupId"); id != "" {
		return []string{id}
	}
	return r.Spec.list("UserGroupIds")
}

func (r *resource) password() string {
	if token := r.Spec.str("AuthToken"); token != "" {
		return token
	}
	return r.Spec.str("InternalPassword")
}

func validateACL(sc scope, r *resource) error {
	f := r.Spec
	f["Engine"] = strings.ToLower(f.str("Engine"))
	if f.str("Engine") != "redis" && f.str("Engine") != "valkey" {
		return invalid("Engine must be redis or valkey.")
	}
	if r.Kind == "usergroup" {
		users := map[string]bool{}
		for _, id := range f.list("UserIds") {
			user, err := sc.require("user", id)
			if err != nil {
				return err
			}
			name := user.Spec.str("UserName")
			if users[name] {
				return protocol.Errorf(http.StatusBadRequest, "DuplicateUserName", "User name %s occurs more than once.", name)
			}
			users[name] = true
		}
		if f.str("Engine") == "redis" && !users["default"] {
			return protocol.Errorf(http.StatusBadRequest, "DefaultUserRequired", "A user with user name default must be included in the user group.")
		}
		return nil
	}
	if f.str("UserName") == "" || strings.ContainsAny(f.str("UserName"), " \t\r\n\x00") {
		return invalid("Invalid UserName.")
	}
	if f.str("AccessString") == "" {
		return invalid("AccessString is required.")
	}
	auth := authMode(r)
	switch auth.Type {
	case "password":
		if len(auth.Passwords) == 0 || len(auth.Passwords) > 2 {
			return invalid("Specify one or two passwords.")
		}
	case "no-password-required", "iam":
	default:
		return invalid("Invalid authentication type: %s", auth.Type)
	}
	return nil
}

func authMode(r *resource) AuthenticationMode {
	var auth AuthenticationMode
	convert(r.Spec["AuthenticationMode"], &auth)
	auth.Type = strings.ToLower(auth.Type)
	if auth.Type != "" {
		return auth
	}
	auth.Passwords = r.Spec.list("Passwords")
	auth.Type = "password"
	if r.Spec.flag("NoPasswordRequired") {
		auth.Type = "no-password-required"
	}
	return auth
}

func userView(sc scope, r *resource, f fields) {
	auth := authMode(r)
	f["Authentication"] = fields{"Type": auth.Type, "PasswordCount": len(auth.Passwords)}
	f["MinimumEngineVersion"] = "6.0"
	groups, _ := list(sc.db, sc.region, "usergroup")
	var ids []string
	for _, group := range groups {
		if slices.Contains(group.Spec.list("UserIds"), r.ID) {
			ids = append(ids, group.ID)
		}
	}
	f["UserGroupIds"] = ids
}

func userGroupView(sc scope, r *resource, f fields) {
	f["MinimumEngineVersion"] = "6.0"
	caches, _ := list(sc.db, sc.region, "")
	var groups, serverless []string
	for _, cache := range caches {
		if !slices.Contains(aclGroups(cache), r.ID) {
			continue
		}
		switch cache.Kind {
		case "replicationgroup":
			groups = append(groups, cache.ID)
		case "serverlesscache":
			serverless = append(serverless, cache.ID)
		}
	}
	f["ReplicationGroups"], f["ServerlessCaches"] = groups, serverless
}

func (s *Service) applyACL(ctx context.Context, sc scope, r *resource, n node, changed *resource) error {
	ids := aclGroups(r)
	if len(ids) == 0 && !r.Spec.flag("HadACL") {
		return nil
	}
	password := r.password()
	out, err := s.command(ctx, n, password, "ACL", "USERS")
	if err != nil {
		return err
	}
	active := map[string]bool{"default": true}
	for _, groupID := range ids {
		group, err := sc.require("usergroup", groupID)
		if err != nil {
			return err
		}
		if changed != nil && changed.Kind == "usergroup" && changed.ID == groupID {
			group = changed
		}
		for _, id := range group.Spec.list("UserIds") {
			user, err := sc.require("user", id)
			if err != nil {
				return err
			}
			if changed != nil && changed.Kind == "user" && changed.ID == id {
				user = changed
			}
			name := user.Spec.str("UserName")
			// Keep this account available for control-plane commands and replication.
			if name == "default" {
				continue
			}
			active[name] = true
			rules := strings.Fields(user.Spec.str("AccessString"))
			auth := authMode(user)
			switch auth.Type {
			case "no-password-required":
				rules = append(rules, "nopass")
			case "password":
				for _, p := range auth.Passwords {
					rules = append(rules, ">"+p)
				}
			case "iam":
				rules = append(rules, "off")
			}
			if err := cacheserver.SetACLUser(ctx, s.client, nodeAddress(n), password, cacheserver.ACLUser{Name: name, Rules: rules}); err != nil {
				return fmt.Errorf("apply ACL for user %s: %w", name, err)
			}
		}
	}
	for _, name := range strings.Fields(out) {
		if !active[name] {
			if _, err := s.command(ctx, n, password, "ACL", "DELUSER", name); err != nil {
				return err
			}
		}
	}
	return nil
}

func configureACLPassword(r *resource) {
	if len(aclGroups(r)) > 0 {
		r.Spec["HadACL"] = true
		if r.Spec.str("InternalPassword") == "" {
			r.Spec["InternalPassword"] = rand.Text()
		}
	}
}
