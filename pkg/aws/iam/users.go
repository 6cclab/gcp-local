package iam

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// User is IAM's User shape.
type User struct {
	Path                string                       `json:"Path"`
	UserName            string                       `json:"UserName"`
	UserId              string                       `json:"UserId"`
	Arn                 string                       `json:"Arn"`
	CreateDate          protocol.Time                `json:"CreateDate"`
	PermissionsBoundary *AttachedPermissionsBoundary `json:"PermissionsBoundary,omitempty"`
	Tags                []Tag                        `json:"Tags,omitempty"`
}

// AccessKeyMetadata is an access key without its secret.
type AccessKeyMetadata struct {
	UserName    string        `json:"UserName"`
	AccessKeyId string        `json:"AccessKeyId"`
	Status      string        `json:"Status"`
	CreateDate  protocol.Time `json:"CreateDate"`
}

// LoginProfile is a user's console password; the password isn't kept.
type LoginProfile struct {
	UserName              string        `json:"UserName"`
	CreateDate            protocol.Time `json:"CreateDate"`
	PasswordResetRequired bool          `json:"PasswordResetRequired"`
}

type userRec struct {
	User User `json:"user"`
	policyHolder
	Groups       []string            `json:"groups,omitempty"`
	Keys         []AccessKeyMetadata `json:"keys,omitempty"`
	LoginProfile *LoginProfile       `json:"login_profile,omitempty"`
	MFA          []string            `json:"mfa,omitempty"` // serial numbers of enabled devices
}

// Group is IAM's Group shape.
type Group struct {
	Path       string        `json:"Path"`
	GroupName  string        `json:"GroupName"`
	GroupId    string        `json:"GroupId"`
	Arn        string        `json:"Arn"`
	CreateDate protocol.Time `json:"CreateDate"`
}

type groupRec struct {
	Group Group `json:"group"`
	policyHolder
}

type createUserIn struct {
	Path                string `json:"Path"`
	UserName            string `json:"UserName"`
	PermissionsBoundary string `json:"PermissionsBoundary"`
	Tags                []Tag  `json:"Tags"`
}

type userOut struct {
	User User `json:"User"`
}

type userNameIn struct {
	UserName string `json:"UserName"`
}

type listUsersIn struct {
	PathPrefix string `json:"PathPrefix"`
	pageIn
}

type listUsersOut struct {
	Users []User `json:"Users"`
	pageOut
}

type updateUserIn struct {
	UserName    string `json:"UserName"`
	NewUserName string `json:"NewUserName"`
	NewPath     string `json:"NewPath"`
}

type tagUserIn struct {
	UserName string `json:"UserName"`
	Tags     []Tag  `json:"Tags"`
}

type untagUserIn struct {
	UserName string   `json:"UserName"`
	TagKeys  []string `json:"TagKeys"`
}

type listUserTagsIn struct {
	UserName string `json:"UserName"`
	pageIn
}

type loginProfileIn struct {
	UserName              string `json:"UserName"`
	Password              string `json:"Password"`
	PasswordResetRequired bool   `json:"PasswordResetRequired"`
}

type loginProfileOut struct {
	LoginProfile LoginProfile `json:"LoginProfile"`
}

type accessKey struct {
	UserName        string        `json:"UserName"`
	AccessKeyId     string        `json:"AccessKeyId"`
	Status          string        `json:"Status"`
	SecretAccessKey string        `json:"SecretAccessKey"`
	CreateDate      protocol.Time `json:"CreateDate"`
}

type createAccessKeyOut struct {
	AccessKey accessKey `json:"AccessKey"`
}

type listAccessKeysIn struct {
	UserName string `json:"UserName"`
	pageIn
}

type listAccessKeysOut struct {
	AccessKeyMetadata []AccessKeyMetadata `json:"AccessKeyMetadata"`
	pageOut
}

type accessKeyIn struct {
	UserName    string `json:"UserName"`
	AccessKeyId string `json:"AccessKeyId"`
	Status      string `json:"Status"`
}

type accessKeyLastUsed struct {
	Region      string `json:"Region"`
	ServiceName string `json:"ServiceName"`
}

type getAccessKeyLastUsedOut struct {
	UserName          string            `json:"UserName"`
	AccessKeyLastUsed accessKeyLastUsed `json:"AccessKeyLastUsed"`
}

type groupNameIn struct {
	GroupName string `json:"GroupName"`
	Path      string `json:"Path"`
}

type groupOut struct {
	Group Group `json:"Group"`
}

type getGroupIn struct {
	GroupName string `json:"GroupName"`
	pageIn
}

type getGroupOut struct {
	Group Group  `json:"Group"`
	Users []User `json:"Users"`
	pageOut
}

type listGroupsIn struct {
	PathPrefix string `json:"PathPrefix"`
	pageIn
}

type listGroupsOut struct {
	Groups []Group `json:"Groups"`
	pageOut
}

type updateGroupIn struct {
	GroupName    string `json:"GroupName"`
	NewGroupName string `json:"NewGroupName"`
	NewPath      string `json:"NewPath"`
}

type groupUserIn struct {
	GroupName string `json:"GroupName"`
	UserName  string `json:"UserName"`
}

type listGroupsForUserIn struct {
	UserName string `json:"UserName"`
	pageIn
}

func (s *Service) registerUsers() {
	t := s.table
	protocol.Register(t, "CreateUser", func(ctx context.Context, in *createUserIn) (*userOut, error) {
		if err := checkName("UserName", in.UserName, 64); err != nil {
			return nil, err
		}
		path, err := checkPath(in.Path)
		if err != nil {
			return nil, err
		}
		tags, err := addTags(nil, in.Tags)
		if err != nil {
			return nil, err
		}
		var rec userRec
		err = s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			rec = userRec{User: User{Path: path, UserName: in.UserName, UserId: awslocal.NewID("AIDA"),
				Arn: arn(c.Account, "user", path, in.UserName), CreateDate: s.stamp(),
				PermissionsBoundary: boundary(in.PermissionsBoundary), Tags: tags}}
			return insert(ctx, tx, kindUser, in.UserName, &rec)
		})
		return &userOut{User: rec.User}, err
	})
	protocol.Register(t, "GetUser", func(ctx context.Context, in *userNameIn) (*userOut, error) {
		if in.UserName == "" {
			// The calling identity. Root and roles aren't IAM users; AWS
			// still answers for root, with the account as the id.
			c := protocol.CallerFrom(ctx)
			name := c.Arn[strings.LastIndex(c.Arn, "/")+1:]
			if !strings.Contains(c.Arn, ":user/") {
				return &userOut{User: User{Path: "/", UserId: c.UserID, Arn: c.Arn}}, nil
			}
			in.UserName = name
		}
		u, _, err := read[userRec](s, ctx, kindUser, in.UserName)
		if err != nil {
			return nil, err
		}
		return &userOut{User: u.User}, nil
	})
	protocol.Register(t, "ListUsers", func(ctx context.Context, in *listUsersIn) (*listUsersOut, error) {
		us, _, err := list[userRec](s, ctx, kindUser)
		if err != nil {
			return nil, err
		}
		us = pathPrefixed(us, in.PathPrefix, func(u userRec) string { return u.User.Path })
		users := make([]User, len(us))
		for i, u := range us {
			users[i] = u.User
			users[i].Tags = nil
		}
		items, po, err := page(users, in.pageIn)
		return &listUsersOut{Users: items, pageOut: po}, err
	})
	protocol.Register(t, "UpdateUser", func(ctx context.Context, in *updateUserIn) (*struct{}, error) {
		return nil, s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			var u userRec
			if err := getIn(ctx, tx, kindUser, in.UserName, &u); err != nil {
				return err
			}
			if in.NewPath != "" {
				path, err := checkPath(in.NewPath)
				if err != nil {
					return err
				}
				u.User.Path = path
			}
			name := u.User.UserName
			if in.NewUserName != "" && in.NewUserName != name {
				if err := checkName("NewUserName", in.NewUserName, 64); err != nil {
					return err
				}
				// Remove first: names are case-insensitive, so "bob" to "Bob"
				// would otherwise conflict with itself.
				if err := remove(ctx, tx, kindUser, name); err != nil {
					return err
				}
				if err := insert(ctx, tx, kindUser, in.NewUserName, &u); err != nil {
					return err
				}
				name = in.NewUserName
				u.User.UserName = name
				for i := range u.Keys {
					u.Keys[i].UserName = name
				}
			}
			u.User.Arn = arn(c.Account, "user", u.User.Path, name)
			// The user's keys act as the user, under its new ARN.
			for _, k := range u.Keys {
				if id, ok := s.creds.Lookup(k.AccessKeyId); ok {
					id.Arn = u.User.Arn
					if err := s.creds.Put(id); err != nil {
						return err
					}
				}
			}
			return put(ctx, tx, kindUser, name, &u)
		})
	})
	protocol.Register(t, "DeleteUser", func(ctx context.Context, in *userNameIn) (*struct{}, error) {
		return nil, s.tx(ctx, func(tx *sql.Tx, _ protocol.Caller) error {
			var u userRec
			if err := getIn(ctx, tx, kindUser, in.UserName, &u); err != nil {
				return err
			}
			switch {
			case len(u.Attached) > 0 || len(u.Inline) > 0:
				return deleteConflict("Cannot delete entity, must detach all policies first.")
			case len(u.Keys) > 0:
				return deleteConflict("Cannot delete entity, must delete access keys first.")
			case len(u.Groups) > 0:
				return deleteConflict("Cannot delete entity, must remove users from group first.")
			case u.LoginProfile != nil:
				return deleteConflict("Cannot delete entity, must delete login profile first.")
			case len(u.MFA) > 0:
				return deleteConflict("Cannot delete entity, must delete MFA device first.")
			}
			return remove(ctx, tx, kindUser, in.UserName)
		})
	})
	protocol.Register(t, "TagUser", func(ctx context.Context, in *tagUserIn) (*struct{}, error) {
		return nil, update(s, ctx, kindUser, in.UserName, func(u *userRec, _ *sql.Tx, _ protocol.Caller) (err error) {
			u.User.Tags, err = addTags(u.User.Tags, in.Tags)
			return err
		})
	})
	protocol.Register(t, "UntagUser", func(ctx context.Context, in *untagUserIn) (*struct{}, error) {
		return nil, update(s, ctx, kindUser, in.UserName, func(u *userRec, _ *sql.Tx, _ protocol.Caller) error {
			u.User.Tags = removeTags(u.User.Tags, in.TagKeys)
			return nil
		})
	})
	protocol.Register(t, "ListUserTags", func(ctx context.Context, in *listUserTagsIn) (*listTagsOut, error) {
		u, _, err := read[userRec](s, ctx, kindUser, in.UserName)
		if err != nil {
			return nil, err
		}
		items, po, err := page(u.User.Tags, in.pageIn)
		return &listTagsOut{Tags: items, pageOut: po}, err
	})
	protocol.Register(t, "PutUserPermissionsBoundary", func(ctx context.Context, in *boundaryIn) (*struct{}, error) {
		return nil, update(s, ctx, kindUser, in.UserName, func(u *userRec, _ *sql.Tx, _ protocol.Caller) error {
			u.User.PermissionsBoundary = boundary(in.PermissionsBoundary)
			return nil
		})
	})
	protocol.Register(t, "DeleteUserPermissionsBoundary", func(ctx context.Context, in *boundaryIn) (*struct{}, error) {
		return nil, update(s, ctx, kindUser, in.UserName, func(u *userRec, _ *sql.Tx, _ protocol.Caller) error {
			u.User.PermissionsBoundary = nil
			return nil
		})
	})

	// Login profiles.
	protocol.Register(t, "CreateLoginProfile", func(ctx context.Context, in *loginProfileIn) (*loginProfileOut, error) {
		var lp LoginProfile
		err := update(s, ctx, kindUser, in.UserName, func(u *userRec, _ *sql.Tx, _ protocol.Caller) error {
			if u.LoginProfile != nil {
				return protocol.Conflict("EntityAlreadyExists", "Login Profile for user %s already exists.", in.UserName)
			}
			lp = LoginProfile{UserName: u.User.UserName, CreateDate: s.stamp(), PasswordResetRequired: in.PasswordResetRequired}
			u.LoginProfile = &lp
			return nil
		})
		return &loginProfileOut{LoginProfile: lp}, err
	})
	protocol.Register(t, "GetLoginProfile", func(ctx context.Context, in *userNameIn) (*loginProfileOut, error) {
		u, _, err := read[userRec](s, ctx, kindUser, in.UserName)
		if err != nil {
			return nil, err
		}
		if u.LoginProfile == nil {
			return nil, protocol.NotFound("NoSuchEntity", "Login Profile for User %s cannot be found.", in.UserName)
		}
		return &loginProfileOut{LoginProfile: *u.LoginProfile}, nil
	})
	protocol.Register(t, "UpdateLoginProfile", func(ctx context.Context, in *loginProfileIn) (*struct{}, error) {
		return nil, update(s, ctx, kindUser, in.UserName, func(u *userRec, _ *sql.Tx, _ protocol.Caller) error {
			if u.LoginProfile == nil {
				return protocol.NotFound("NoSuchEntity", "Login Profile for User %s cannot be found.", in.UserName)
			}
			u.LoginProfile.PasswordResetRequired = in.PasswordResetRequired
			return nil
		})
	})
	protocol.Register(t, "DeleteLoginProfile", func(ctx context.Context, in *userNameIn) (*struct{}, error) {
		return nil, update(s, ctx, kindUser, in.UserName, func(u *userRec, _ *sql.Tx, _ protocol.Caller) error {
			if u.LoginProfile == nil {
				return protocol.NotFound("NoSuchEntity", "Login Profile for User %s cannot be found.", in.UserName)
			}
			u.LoginProfile = nil
			return nil
		})
	})

	// Access keys. Each is recorded with the credentials, so requests signed
	// with it act as the user.
	protocol.Register(t, "CreateAccessKey", func(ctx context.Context, in *userNameIn) (*createAccessKeyOut, error) {
		var key accessKey
		err := update(s, ctx, kindUser, in.UserName, func(u *userRec, _ *sql.Tx, c protocol.Caller) error {
			if len(u.Keys) >= 2 {
				return protocol.Conflict("LimitExceeded", "Cannot exceed quota for AccessKeysPerUser: 2")
			}
			key = accessKey{UserName: u.User.UserName, AccessKeyId: awslocal.NewID("AKIA"), Status: "Active",
				SecretAccessKey: awslocal.RandomSecret(40), CreateDate: s.stamp()}
			u.Keys = append(u.Keys, AccessKeyMetadata{UserName: key.UserName, AccessKeyId: key.AccessKeyId, Status: key.Status, CreateDate: key.CreateDate})
			return s.creds.Put(awslocal.Identity{AccessKey: key.AccessKeyId, Secret: key.SecretAccessKey,
				Account: c.Account, Arn: u.User.Arn, UserID: u.User.UserId})
		})
		return &createAccessKeyOut{AccessKey: key}, err
	})
	protocol.Register(t, "ListAccessKeys", func(ctx context.Context, in *listAccessKeysIn) (*listAccessKeysOut, error) {
		u, _, err := read[userRec](s, ctx, kindUser, in.UserName)
		if err != nil {
			return nil, err
		}
		items, po, err := page(u.Keys, in.pageIn)
		return &listAccessKeysOut{AccessKeyMetadata: items, pageOut: po}, err
	})
	protocol.Register(t, "UpdateAccessKey", func(ctx context.Context, in *accessKeyIn) (*struct{}, error) {
		if in.Status != "Active" && in.Status != "Inactive" {
			return nil, protocol.Invalid("Status must be Active or Inactive.")
		}
		return nil, update(s, ctx, kindUser, in.UserName, func(u *userRec, _ *sql.Tx, _ protocol.Caller) error {
			i := slices.IndexFunc(u.Keys, func(k AccessKeyMetadata) bool { return k.AccessKeyId == in.AccessKeyId })
			if i < 0 {
				return protocol.NotFound("NoSuchEntity", "The Access Key with id %s cannot be found.", in.AccessKeyId)
			}
			u.Keys[i].Status = in.Status
			return nil
		})
	})
	protocol.Register(t, "DeleteAccessKey", func(ctx context.Context, in *accessKeyIn) (*struct{}, error) {
		return nil, update(s, ctx, kindUser, in.UserName, func(u *userRec, _ *sql.Tx, _ protocol.Caller) error {
			i := slices.IndexFunc(u.Keys, func(k AccessKeyMetadata) bool { return k.AccessKeyId == in.AccessKeyId })
			if i < 0 {
				return protocol.NotFound("NoSuchEntity", "The Access Key with id %s cannot be found.", in.AccessKeyId)
			}
			u.Keys = slices.Delete(u.Keys, i, i+1)
			return s.creds.Delete(in.AccessKeyId)
		})
	})
	protocol.Register(t, "GetAccessKeyLastUsed", func(ctx context.Context, in *accessKeyIn) (*getAccessKeyLastUsedOut, error) {
		id, ok := s.creds.Lookup(in.AccessKeyId)
		if !ok || !strings.Contains(id.Arn, ":user/") {
			return nil, protocol.NotFound("NoSuchEntity", "The Access Key with id %s cannot be found.", in.AccessKeyId)
		}
		return &getAccessKeyLastUsedOut{UserName: id.Arn[strings.LastIndex(id.Arn, "/")+1:],
			AccessKeyLastUsed: accessKeyLastUsed{Region: "N/A", ServiceName: "N/A"}}, nil
	})
}

func (s *Service) registerGroups() {
	t := s.table
	protocol.Register(t, "CreateGroup", func(ctx context.Context, in *groupNameIn) (*groupOut, error) {
		if err := checkName("GroupName", in.GroupName, 128); err != nil {
			return nil, err
		}
		path, err := checkPath(in.Path)
		if err != nil {
			return nil, err
		}
		var rec groupRec
		err = s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			rec = groupRec{Group: Group{Path: path, GroupName: in.GroupName, GroupId: awslocal.NewID("AGPA"),
				Arn: arn(c.Account, "group", path, in.GroupName), CreateDate: s.stamp()}}
			return insert(ctx, tx, kindGroup, in.GroupName, &rec)
		})
		return &groupOut{Group: rec.Group}, err
	})
	protocol.Register(t, "GetGroup", func(ctx context.Context, in *getGroupIn) (*getGroupOut, error) {
		g, _, err := read[groupRec](s, ctx, kindGroup, in.GroupName)
		if err != nil {
			return nil, err
		}
		us, _, err := list[userRec](s, ctx, kindUser)
		if err != nil {
			return nil, err
		}
		var members []User
		for _, u := range us {
			if slices.ContainsFunc(u.Groups, func(n string) bool { return strings.EqualFold(n, g.Group.GroupName) }) {
				u.User.Tags = nil
				members = append(members, u.User)
			}
		}
		items, po, err := page(members, in.pageIn)
		return &getGroupOut{Group: g.Group, Users: items, pageOut: po}, err
	})
	protocol.Register(t, "ListGroups", func(ctx context.Context, in *listGroupsIn) (*listGroupsOut, error) {
		gs, _, err := list[groupRec](s, ctx, kindGroup)
		if err != nil {
			return nil, err
		}
		gs = pathPrefixed(gs, in.PathPrefix, func(g groupRec) string { return g.Group.Path })
		groups := make([]Group, len(gs))
		for i, g := range gs {
			groups[i] = g.Group
		}
		items, po, err := page(groups, in.pageIn)
		return &listGroupsOut{Groups: items, pageOut: po}, err
	})
	protocol.Register(t, "UpdateGroup", func(ctx context.Context, in *updateGroupIn) (*struct{}, error) {
		return nil, s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			var g groupRec
			if err := getIn(ctx, tx, kindGroup, in.GroupName, &g); err != nil {
				return err
			}
			if in.NewPath != "" {
				path, err := checkPath(in.NewPath)
				if err != nil {
					return err
				}
				g.Group.Path = path
			}
			name := g.Group.GroupName
			if in.NewGroupName != "" && in.NewGroupName != name {
				if err := checkName("NewGroupName", in.NewGroupName, 128); err != nil {
					return err
				}
				if err := remove(ctx, tx, kindGroup, name); err != nil {
					return err
				}
				if err := insert(ctx, tx, kindGroup, in.NewGroupName, &g); err != nil {
					return err
				}
				us, err := all[userRec](ctx, tx, kindUser)
				if err != nil {
					return err
				}
				for _, u := range us {
					if i := slices.IndexFunc(u.Groups, func(n string) bool { return strings.EqualFold(n, name) }); i >= 0 {
						u.Groups[i] = in.NewGroupName
						if err := put(ctx, tx, kindUser, u.User.UserName, &u); err != nil {
							return err
						}
					}
				}
				name = in.NewGroupName
				g.Group.GroupName = name
			}
			g.Group.Arn = arn(c.Account, "group", g.Group.Path, name)
			return put(ctx, tx, kindGroup, name, &g)
		})
	})
	protocol.Register(t, "DeleteGroup", func(ctx context.Context, in *groupNameIn) (*struct{}, error) {
		return nil, s.tx(ctx, func(tx *sql.Tx, _ protocol.Caller) error {
			var g groupRec
			if err := getIn(ctx, tx, kindGroup, in.GroupName, &g); err != nil {
				return err
			}
			if len(g.Attached) > 0 || len(g.Inline) > 0 {
				return deleteConflict("Cannot delete entity, must detach all policies first.")
			}
			us, err := all[userRec](ctx, tx, kindUser)
			if err != nil {
				return err
			}
			for _, u := range us {
				if slices.ContainsFunc(u.Groups, func(n string) bool { return strings.EqualFold(n, in.GroupName) }) {
					return deleteConflict("Cannot delete entity, must remove users from group first.")
				}
			}
			return remove(ctx, tx, kindGroup, in.GroupName)
		})
	})
	protocol.Register(t, "AddUserToGroup", func(ctx context.Context, in *groupUserIn) (*struct{}, error) {
		return nil, update(s, ctx, kindUser, in.UserName, func(u *userRec, tx *sql.Tx, _ protocol.Caller) error {
			var g groupRec
			if err := getIn(ctx, tx, kindGroup, in.GroupName, &g); err != nil {
				return err
			}
			if !slices.ContainsFunc(u.Groups, func(n string) bool { return strings.EqualFold(n, g.Group.GroupName) }) {
				u.Groups = append(u.Groups, g.Group.GroupName)
			}
			return nil
		})
	})
	protocol.Register(t, "RemoveUserFromGroup", func(ctx context.Context, in *groupUserIn) (*struct{}, error) {
		return nil, update(s, ctx, kindUser, in.UserName, func(u *userRec, tx *sql.Tx, _ protocol.Caller) error {
			var g groupRec
			if err := getIn(ctx, tx, kindGroup, in.GroupName, &g); err != nil {
				return err
			}
			u.Groups = slices.DeleteFunc(u.Groups, func(n string) bool { return strings.EqualFold(n, in.GroupName) })
			return nil
		})
	})
	protocol.Register(t, "ListGroupsForUser", func(ctx context.Context, in *listGroupsForUserIn) (*listGroupsOut, error) {
		u, c, err := read[userRec](s, ctx, kindUser, in.UserName)
		if err != nil {
			return nil, err
		}
		db, err := s.dbs.For(c.Account)
		if err != nil {
			return nil, err
		}
		var groups []Group
		for _, name := range u.Groups {
			var g groupRec
			if err := getIn(ctx, db, kindGroup, name, &g); err == nil {
				groups = append(groups, g.Group)
			}
		}
		items, po, err := page(groups, in.pageIn)
		return &listGroupsOut{Groups: items, pageOut: po}, err
	})
}
