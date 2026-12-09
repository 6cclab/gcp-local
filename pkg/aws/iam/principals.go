package iam

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Roles, users and groups all take managed and inline policies. Their
// operations differ only in the name member (RoleName, UserName, GroupName),
// so one input type carries all three and each operation reads the one set.

type principalName struct {
	RoleName  string `json:"RoleName,omitempty"`
	UserName  string `json:"UserName,omitempty"`
	GroupName string `json:"GroupName,omitempty"`
}

func (p principalName) name() string { return p.RoleName + p.UserName + p.GroupName }

func principalNameFor(kind, name string) principalName {
	switch kind {
	case kindRole:
		return principalName{RoleName: name}
	case kindUser:
		return principalName{UserName: name}
	}
	return principalName{GroupName: name}
}

// policyHolder is the part of a role, user or group record that holds policies.
type policyHolder struct {
	Inline   inlinePolicies `json:"inline,omitempty"`
	Attached []string       `json:"attached,omitempty"` // managed policy ARNs, in attach order
}

func (h *policyHolder) holder() *policyHolder { return h }

type holderRec interface{ holder() *policyHolder }

func newHolder(kind string) holderRec {
	switch kind {
	case kindRole:
		return &roleRec{}
	case kindUser:
		return &userRec{}
	}
	return &groupRec{}
}

// updateHolder reads a role, user or group, lets f change its policies, and
// writes it back.
func (s *Service) updateHolder(ctx context.Context, kind, name string, f func(*policyHolder, *sql.Tx, protocol.Caller) error) error {
	return s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
		rec := newHolder(kind)
		if err := getIn(ctx, tx, kind, name, rec); err != nil {
			return err
		}
		if err := f(rec.holder(), tx, c); err != nil {
			return err
		}
		return put(ctx, tx, kind, name, rec)
	})
}

func (s *Service) readHolder(ctx context.Context, kind, name string) (*policyHolder, error) {
	c := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(c.Account)
	if err != nil {
		return nil, err
	}
	rec := newHolder(kind)
	if err := getIn(ctx, db, kind, name, rec); err != nil {
		return nil, err
	}
	return rec.holder(), nil
}

// AttachedPolicy is a managed policy attached to a role, user or group.
type AttachedPolicy struct {
	PolicyName string `json:"PolicyName"`
	PolicyArn  string `json:"PolicyArn"`
}

type attachIn struct {
	principalName
	PolicyArn string `json:"PolicyArn"`
}

type listAttachedIn struct {
	principalName
	PathPrefix string `json:"PathPrefix"`
	pageIn
}

type listAttachedOut struct {
	AttachedPolicies []AttachedPolicy `json:"AttachedPolicies"`
	pageOut
}

type putInlineIn struct {
	principalName
	PolicyName     string `json:"PolicyName"`
	PolicyDocument string `json:"PolicyDocument"`
}

type inlineIn struct {
	principalName
	PolicyName string `json:"PolicyName"`
}

type getInlineOut struct {
	principalName
	PolicyName     string `json:"PolicyName"`
	PolicyDocument string `json:"PolicyDocument"`
}

type listInlineIn struct {
	principalName
	pageIn
}

type listInlineOut struct {
	PolicyNames []string `json:"PolicyNames"`
	pageOut
}

func (s *Service) registerPrincipalPolicies() {
	for _, k := range []struct{ kind, word string }{{kindRole, "Role"}, {kindUser, "User"}, {kindGroup, "Group"}} {
		kind := k.kind
		protocol.Register(s.table, "Attach"+k.word+"Policy", func(ctx context.Context, in *attachIn) (*struct{}, error) {
			return nil, s.updateHolder(ctx, kind, in.name(), func(h *policyHolder, tx *sql.Tx, c protocol.Caller) error {
				if err := s.checkAttachable(ctx, tx, c, in.PolicyArn); err != nil {
					return err
				}
				if !slices.Contains(h.Attached, in.PolicyArn) {
					h.Attached = append(h.Attached, in.PolicyArn)
				}
				return nil
			})
		})
		protocol.Register(s.table, "Detach"+k.word+"Policy", func(ctx context.Context, in *attachIn) (*struct{}, error) {
			return nil, s.updateHolder(ctx, kind, in.name(), func(h *policyHolder, _ *sql.Tx, _ protocol.Caller) error {
				i := slices.Index(h.Attached, in.PolicyArn)
				if i < 0 {
					return protocol.NotFound("NoSuchEntity", "Policy %s was not found.", in.PolicyArn)
				}
				h.Attached = slices.Delete(h.Attached, i, i+1)
				return nil
			})
		})
		protocol.Register(s.table, "ListAttached"+k.word+"Policies", func(ctx context.Context, in *listAttachedIn) (*listAttachedOut, error) {
			h, err := s.readHolder(ctx, kind, in.name())
			if err != nil {
				return nil, err
			}
			var all []AttachedPolicy
			for _, a := range h.Attached {
				if p, ok := parsePolicyArn(a); ok && strings.HasPrefix(p.path, defaultPath(in.PathPrefix)) {
					all = append(all, AttachedPolicy{PolicyName: p.name, PolicyArn: a})
				}
			}
			items, po, err := page(all, in.pageIn)
			return &listAttachedOut{AttachedPolicies: items, pageOut: po}, err
		})
		protocol.Register(s.table, "Put"+k.word+"Policy", func(ctx context.Context, in *putInlineIn) (*struct{}, error) {
			if err := checkName("PolicyName", in.PolicyName, 128); err != nil {
				return nil, err
			}
			if err := checkDocument(in.PolicyDocument); err != nil {
				return nil, err
			}
			return nil, s.updateHolder(ctx, kind, in.name(), func(h *policyHolder, _ *sql.Tx, _ protocol.Caller) error {
				if h.Inline == nil {
					h.Inline = inlinePolicies{}
				}
				h.Inline[in.PolicyName] = in.PolicyDocument
				return nil
			})
		})
		protocol.Register(s.table, "Get"+k.word+"Policy", func(ctx context.Context, in *inlineIn) (*getInlineOut, error) {
			h, err := s.readHolder(ctx, kind, in.name())
			if err != nil {
				return nil, err
			}
			doc, ok := h.Inline[in.PolicyName]
			if !ok {
				return nil, protocol.NotFound("NoSuchEntity", "The %s policy with name %s cannot be found.", kindTitles[kind], in.PolicyName)
			}
			return &getInlineOut{principalName: principalNameFor(kind, in.name()), PolicyName: in.PolicyName, PolicyDocument: encodeDoc(doc)}, nil
		})
		protocol.Register(s.table, "Delete"+k.word+"Policy", func(ctx context.Context, in *inlineIn) (*struct{}, error) {
			return nil, s.updateHolder(ctx, kind, in.name(), func(h *policyHolder, _ *sql.Tx, _ protocol.Caller) error {
				if _, ok := h.Inline[in.PolicyName]; !ok {
					return protocol.NotFound("NoSuchEntity", "The %s policy with name %s cannot be found.", kindTitles[kind], in.PolicyName)
				}
				delete(h.Inline, in.PolicyName)
				return nil
			})
		})
		protocol.Register(s.table, "List"+k.word+"Policies", func(ctx context.Context, in *listInlineIn) (*listInlineOut, error) {
			h, err := s.readHolder(ctx, kind, in.name())
			if err != nil {
				return nil, err
			}
			items, po, err := page(h.Inline.names(), in.pageIn)
			return &listInlineOut{PolicyNames: items, pageOut: po}, err
		})
	}
}

func defaultPath(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

// checkAttachable accepts an AWS managed policy (arn:aws:iam::aws:policy/...)
// without looking it up: aws-local doesn't ship AWS's catalogue of them. An
// account's own policy has to exist.
func (s *Service) checkAttachable(ctx context.Context, tx *sql.Tx, c protocol.Caller, policyArn string) error {
	p, ok := parsePolicyArn(policyArn)
	if !ok {
		return protocol.Invalid("%q isn't a policy ARN.", policyArn)
	}
	if p.account == "aws" {
		return nil
	}
	if p.account != c.Account || !exists(ctx, tx, kindPolicy, p.name) {
		return protocol.NotFound("NoSuchEntity", "Policy %s does not exist or is not attachable.", policyArn)
	}
	return nil
}

// holdersOf lists the roles, users and groups a managed policy is attached to.
func holdersOf(ctx context.Context, q querier, policyArn string) (roles, users, groups []string, err error) {
	rs, err := all[roleRec](ctx, q, kindRole)
	if err != nil {
		return
	}
	for _, r := range rs {
		if slices.Contains(r.Attached, policyArn) {
			roles = append(roles, r.Role.RoleName)
		}
	}
	us, err := all[userRec](ctx, q, kindUser)
	if err != nil {
		return
	}
	for _, u := range us {
		if slices.Contains(u.Attached, policyArn) {
			users = append(users, u.User.UserName)
		}
	}
	gs, err := all[groupRec](ctx, q, kindGroup)
	if err != nil {
		return
	}
	for _, g := range gs {
		if slices.Contains(g.Attached, policyArn) {
			groups = append(groups, g.Group.GroupName)
		}
	}
	return
}
