package organizations

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/mail"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

var roleName = regexp.MustCompile(`^[A-Za-z0-9_+=,.@-]{1,64}$`)

func (st *state) addAccount(id, name, email, method string, joined float64, tags []Tag) {
	st.Accounts[id] = &account{entity: entity{id, st.arn("account", id), name}, Email: email,
		State: "ACTIVE", Status: "ACTIVE", JoinedMethod: method, JoinedTimestamp: joined}
	st.Parents[id] = st.Root.Id
	st.addTarget(id, tags)
}

func (s *Service) registerAccounts() {
	s.operation("CreateAccount", manager, true, func(_ context.Context, st *state, in *input) (object, error) {
		addr, err := mail.ParseAddress(in.Email)
		if err != nil || addr.Address != in.Email || len(in.AccountName) == 0 || len(in.AccountName) > 50 {
			return nil, invalid()
		}
		for _, a := range st.Accounts {
			if strings.EqualFold(a.Email, in.Email) {
				return nil, failure("ConstraintViolationException", "An account with that email already exists.")
			}
		}
		role := in.RoleName
		if role == "" {
			role = "OrganizationAccountAccessRole"
		}
		if !roleName.MatchString(role) {
			return nil, invalid()
		}
		var accountID string
		for {
			accountID = fmt.Sprintf("%012d", 100000000000+st.next())
			if st.Accounts[accountID] != nil {
				continue
			}
			_, err := os.Stat(awslocal.AccountDir(s.stateDir, accountID))
			if os.IsNotExist(err) {
				break
			}
			if err != nil {
				return nil, err
			}
		}
		id := fmt.Sprintf("car-%032x", st.next())
		now := epoch(s.now())
		st.addAccount(accountID, in.AccountName, in.Email, "CREATED", now, in.Tags)
		st.Accounts[accountID].State = "PENDING_ACTIVATION"
		st.Accounts[accountID].Status = "PENDING_ACTIVATION"
		request := &accountRequest{Id: id, AccountName: in.AccountName, AccountId: accountID, State: "IN_PROGRESS", RequestedTimestamp: now}
		st.Requests[id] = request
		st.RequestRoles[id] = role
		return object{"CreateAccountStatus": requestOutput(request)}, nil
	})
	s.operation("DescribeCreateAccountStatus", manager, true, func(ctx context.Context, st *state, in *input) (object, error) {
		req := st.Requests[in.CreateAccountRequestId]
		if req == nil {
			return nil, missing("CreateAccountStatus")
		}
		s.completeAccount(ctx, st, req)
		return object{"CreateAccountStatus": requestOutput(req)}, nil
	})
	s.operation("ListCreateAccountStatus", manager, false, func(_ context.Context, st *state, in *input) (object, error) {
		items := []accountRequest{}
		for _, id := range keys(st.Requests) {
			req := st.Requests[id]
			if len(in.States) == 0 || slices.Contains(in.States, req.State) {
				items = append(items, requestOutput(req))
			}
		}
		return page(in, "CreateAccountStatuses", items)
	})
	s.operation("DescribeAccount", member, false, func(_ context.Context, st *state, in *input) (object, error) {
		account := st.Accounts[in.AccountId]
		if account == nil || account.State == "PENDING_ACTIVATION" {
			return nil, missing("Account")
		}
		return object{"Account": account}, nil
	})
	for _, name := range []string{"ListAccounts", "ListAccountsForParent"} {
		s.operation(name, member, false, func(_ context.Context, st *state, in *input) (object, error) {
			if name == "ListAccountsForParent" && !st.isParent(in.ParentId) {
				return nil, missing("Parent")
			}
			items := []*account{}
			for _, id := range keys(st.Accounts) {
				if account := st.Accounts[id]; account.State != "PENDING_ACTIVATION" && (name == "ListAccounts" || st.Parents[id] == in.ParentId) {
					items = append(items, account)
				}
			}
			return page(in, "Accounts", items)
		})
	}
	s.operation("MoveAccount", manager, true, func(_ context.Context, st *state, in *input) (object, error) {
		if st.Accounts[in.AccountId] == nil {
			return nil, missing("Account")
		}
		if !st.isParent(in.SourceParentId) || !st.isParent(in.DestinationParentId) {
			return nil, missing("Parent")
		}
		if st.Parents[in.AccountId] != in.SourceParentId {
			return nil, missing("SourceParent")
		}
		if in.SourceParentId == in.DestinationParentId {
			return nil, failure("DuplicateAccountException", "The account is already a child of the destination parent.")
		}
		st.Parents[in.AccountId] = in.DestinationParentId
		return object{}, nil
	})
	for _, name := range []string{"RemoveAccountFromOrganization", "CloseAccount", "LeaveOrganization"} {
		scope := manager
		if name == "LeaveOrganization" {
			scope = member
		}
		s.operation(name, scope, true, func(ctx context.Context, st *state, in *input) (object, error) {
			id := in.AccountId
			if name == "LeaveOrganization" {
				id = protocol.CallerFrom(ctx).Account
			}
			a := st.Accounts[id]
			if a == nil {
				return nil, missing("Account")
			}
			if id == st.Organization.MasterAccountId || a.State == "PENDING_ACTIVATION" {
				return nil, failure("ConstraintViolationException", "The account cannot be removed or closed.")
			}
			if name == "CloseAccount" {
				a.State, a.Status = "SUSPENDED", "SUSPENDED"
			} else {
				delete(st.Accounts, id)
				st.removeTarget(id)
			}
			return object{}, nil
		})
	}
	s.registerHandshakes()
}

func requestOutput(req *accountRequest) accountRequest {
	out := *req
	if out.State != "SUCCEEDED" {
		out.AccountId = ""
	}
	return out
}

func (s *Service) completeAccount(ctx context.Context, st *state, req *accountRequest) bool {
	now := epoch(s.now())
	if req.State != "IN_PROGRESS" || now < req.RequestedTimestamp+1 {
		return false
	}
	req.CompletedTimestamp = now
	if s.ProvisionAccount != nil {
		if err := s.ProvisionAccount(ctx, req.AccountId, st.RequestRoles[req.Id], st.Organization.MasterAccountId); err != nil {
			req.State, req.FailureReason = "FAILED", "INTERNAL_FAILURE"
			delete(st.Accounts, req.AccountId)
			st.removeTarget(req.AccountId)
			return true
		}
	}
	req.State = "SUCCEEDED"
	st.Accounts[req.AccountId].State, st.Accounts[req.AccountId].Status = "ACTIVE", "ACTIVE"
	return true
}

func (s *Service) Tick(ctx context.Context) {
	if err := s.advance(ctx); err != nil {
		log.Printf("organizations: advance account creation: %v", err)
	}
}

func (s *Service) advance(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.read(ctx)
	if err != nil {
		return err
	}
	changed := false
	for _, req := range st.Requests {
		if s.completeAccount(ctx, st, req) {
			changed = true
		}
	}
	if changed {
		return s.write(ctx, st)
	}
	return nil
}

func (s *Service) registerHandshakes() {
	s.operation("InviteAccountToOrganization", manager, true, func(_ context.Context, st *state, in *input) (object, error) {
		if in.Target.Type != "ACCOUNT" || !awslocal.ValidAccount(in.Target.Id) {
			return nil, invalid()
		}
		if st.Accounts[in.Target.Id] != nil {
			return nil, failure("AccountAlreadyRegisteredException", "The account is already in the organization.")
		}
		for _, h := range st.Handshakes {
			if h.State == "OPEN" && h.Parties[1]["Id"] == in.Target.Id && h.ExpirationTimestamp > epoch(s.now()) {
				return nil, failure("DuplicateHandshakeException", "An invitation for that account already exists.")
			}
		}
		id := fmt.Sprintf("h-%016x", st.next())
		h := &handshake{Id: id, Arn: st.arn("handshake", id), Action: "INVITE", State: "OPEN", RequestedTimestamp: epoch(s.now()),
			ExpirationTimestamp: epoch(s.now().Add(15 * 24 * time.Hour)),
			Parties:             []object{{"Id": st.Organization.Id, "Type": "ORGANIZATION"}, {"Id": in.Target.Id, "Type": "ACCOUNT"}},
			Resources:           []object{{"Value": st.Organization.Id, "Type": "ORGANIZATION"}, {"Value": in.Target.Id, "Type": "ACCOUNT"}}}
		st.Handshakes[id] = h
		return object{"Handshake": h}, nil
	})
	for _, name := range []string{"DescribeHandshake", "AcceptHandshake", "DeclineHandshake", "CancelHandshake"} {
		s.operation(name, invitee, name != "DescribeHandshake", func(ctx context.Context, st *state, in *input) (object, error) {
			h := st.Handshakes[in.HandshakeId]
			if h == nil {
				return nil, missing("Handshake")
			}
			caller := protocol.CallerFrom(ctx).Account
			manager := caller == st.Organization.MasterAccountId
			invited := h.Parties[1]["Id"] == caller
			if !(name == "DescribeHandshake" && (manager || invited) || name == "CancelHandshake" && manager ||
				(name == "AcceptHandshake" || name == "DeclineHandshake") && invited) {
				return nil, failure("AccessDeniedException", "You don't have permissions to access this resource.")
			}
			result := *h
			if h.State == "OPEN" && h.ExpirationTimestamp <= epoch(s.now()) {
				result.State = "EXPIRED"
			}
			if name == "DescribeHandshake" {
				return object{"Handshake": result}, nil
			}
			if result.State != "OPEN" {
				return nil, failure("InvalidHandshakeTransitionException", "The handshake is no longer open.")
			}
			switch name {
			case "AcceptHandshake":
				if st.Accounts[caller] != nil {
					return nil, failure("AlreadyInOrganizationException", "The account is already a member of an organization.")
				}
				st.addAccount(caller, caller, caller+"@aws-local.invalid", "INVITED", epoch(s.now()), nil)
				h.State = "ACCEPTED"
			case "DeclineHandshake":
				h.State = "DECLINED"
			case "CancelHandshake":
				h.State = "CANCELED"
			}
			return object{"Handshake": h}, nil
		})
	}
	for _, name := range []string{"ListHandshakesForAccount", "ListHandshakesForOrganization"} {
		scope := invitee
		if name == "ListHandshakesForOrganization" {
			scope = manager
		}
		s.operation(name, scope, false, func(ctx context.Context, st *state, in *input) (object, error) {
			var filter struct{ ActionType string }
			_ = json.Unmarshal(in.Filter, &filter)
			items := []handshake{}
			for _, id := range keys(st.Handshakes) {
				h := *st.Handshakes[id]
				if name == "ListHandshakesForAccount" && h.Parties[1]["Id"] != protocol.CallerFrom(ctx).Account {
					continue
				}
				if filter.ActionType != "" && filter.ActionType != h.Action {
					continue
				}
				if h.State == "OPEN" && h.ExpirationTimestamp <= epoch(s.now()) {
					h.State = "EXPIRED"
				}
				items = append(items, h)
			}
			return page(in, "Handshakes", items)
		})
	}
}
