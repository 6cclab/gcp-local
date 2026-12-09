package organizations

import (
	"context"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

func tagMap(tags []Tag) map[string]string {
	result := map[string]string{}
	for _, tag := range tags {
		result[tag.Key] = tag.Value
	}
	return result
}

func (s *Service) registerAdministration() {
	for _, name := range []string{"TagResource", "UntagResource", "ListTagsForResource"} {
		scope := manager
		if name == "ListTagsForResource" {
			scope = member
		}
		s.operation(name, scope, scope == manager, func(_ context.Context, st *state, in *input) (object, error) {
			if _, ok := st.target(in.ResourceId); !ok && st.Policies[in.ResourceId] == nil {
				return nil, missing("Target")
			}
			tags := st.Tags[in.ResourceId]
			switch name {
			case "TagResource":
				if tags == nil {
					tags = map[string]string{}
					st.Tags[in.ResourceId] = tags
				}
				for _, tag := range in.Tags {
					if tag.Key == "" || len(tag.Key) > 128 || len(tag.Value) > 256 || strings.HasPrefix(strings.ToLower(tag.Key), "aws:") {
						return nil, invalid()
					}
					tags[tag.Key] = tag.Value
				}
				if len(tags) > 50 {
					return nil, failure("TooManyTagsException", "A resource can have at most 50 tags.")
				}
			case "UntagResource":
				for _, key := range in.TagKeys {
					delete(tags, key)
				}
			default:
				items := []Tag{}
				for _, key := range keys(tags) {
					items = append(items, Tag{key, tags[key]})
				}
				return page(in, "Tags", items)
			}
			return object{}, nil
		})
	}
	for _, name := range []string{"EnableAWSServiceAccess", "DisableAWSServiceAccess", "ListAWSServiceAccessForOrganization"} {
		s.operation(name, manager, name != "ListAWSServiceAccessForOrganization", func(_ context.Context, st *state, in *input) (object, error) {
			if name == "ListAWSServiceAccessForOrganization" {
				items := []object{}
				for _, service := range keys(st.Services) {
					items = append(items, object{"ServicePrincipal": service, "DateEnabled": st.Services[service]})
				}
				return page(in, "EnabledServicePrincipals", items)
			}
			if !strings.HasSuffix(in.ServicePrincipal, ".amazonaws.com") {
				return nil, invalid()
			}
			if name == "EnableAWSServiceAccess" {
				if _, exists := st.Services[in.ServicePrincipal]; !exists {
					st.Services[in.ServicePrincipal] = epoch(s.now())
				}
			} else {
				delete(st.Services, in.ServicePrincipal)
				for _, services := range st.Delegates {
					delete(services, in.ServicePrincipal)
				}
			}
			return object{}, nil
		})
	}
	for _, name := range []string{"RegisterDelegatedAdministrator", "DeregisterDelegatedAdministrator"} {
		s.operation(name, manager, true, func(_ context.Context, st *state, in *input) (object, error) {
			if st.Accounts[in.AccountId] == nil {
				return nil, missing("Account")
			}
			if st.Accounts[in.AccountId].State != "ACTIVE" || in.AccountId == st.Organization.MasterAccountId {
				return nil, invalid()
			}
			if _, ok := st.Services[in.ServicePrincipal]; !ok {
				return nil, failure("ConstraintViolationException", "Trusted access is not enabled for the service.")
			}
			services := st.Delegates[in.AccountId]
			if name == "RegisterDelegatedAdministrator" {
				if services == nil {
					services = map[string]float64{}
					st.Delegates[in.AccountId] = services
				}
				if _, exists := services[in.ServicePrincipal]; exists {
					return nil, failure("AccountAlreadyRegisteredException", "The account is already a delegated administrator.")
				}
				services[in.ServicePrincipal] = epoch(s.now())
			} else {
				if _, exists := services[in.ServicePrincipal]; !exists {
					return nil, failure("AccountNotRegisteredException", "The account is not a delegated administrator.")
				}
				delete(services, in.ServicePrincipal)
			}
			return object{}, nil
		})
	}
	s.operation("ListDelegatedAdministrators", member, false, func(_ context.Context, st *state, in *input) (object, error) {
		type administrator struct {
			account
			DelegationEnabledDate float64
		}
		items := []administrator{}
		for _, id := range keys(st.Delegates) {
			services := st.Delegates[id]
			for _, service := range keys(services) {
				if in.ServicePrincipal == "" || service == in.ServicePrincipal {
					items = append(items, administrator{*st.Accounts[id], services[service]})
					break
				}
			}
		}
		return page(in, "DelegatedAdministrators", items)
	})
	s.operation("ListDelegatedServicesForAccount", member, false, func(_ context.Context, st *state, in *input) (object, error) {
		if st.Accounts[in.AccountId] == nil {
			return nil, missing("Account")
		}
		items := []object{}
		for _, service := range keys(st.Delegates[in.AccountId]) {
			items = append(items, object{"ServicePrincipal": service, "DelegationEnabledDate": st.Delegates[in.AccountId][service]})
		}
		return page(in, "DelegatedServices", items)
	})
}

// IdentityCenter returns the instance owner if the caller can administer it.
func (s *Service) IdentityCenter(ctx context.Context) (organizationID, management string, allowed bool, err error) {
	st, err := s.read(ctx)
	if err != nil || st.Organization == nil {
		return "", "", false, err
	}
	caller := protocol.CallerFrom(ctx).Account
	_, delegated := st.Delegates[caller]["sso.amazonaws.com"]
	return st.Organization.Id, st.Organization.MasterAccountId, caller == st.Organization.MasterAccountId || delegated, nil
}

// ActiveAccount reports whether an account can receive newly provisioned roles.
func (s *Service) ActiveAccount(ctx context.Context, id string) (bool, error) {
	st, err := s.read(ctx)
	if err != nil {
		return false, err
	}
	a := st.Accounts[id]
	return a != nil && a.State == "ACTIVE", nil
}
