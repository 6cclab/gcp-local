package cognito

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Resource servers, domains and identity providers: stored, and for
// resource servers read back as the scopes a client may ask for.

type resourceScope struct {
	ScopeName        string `json:"ScopeName"`
	ScopeDescription string `json:"ScopeDescription"`
}

type resourceServer struct {
	UserPoolId string          `json:"UserPoolId"`
	Identifier string          `json:"Identifier"`
	Name       string          `json:"Name"`
	Scopes     []resourceScope `json:"Scopes,omitempty"`
}

type resourceServerOutput struct {
	ResourceServer *resourceServer `json:"ResourceServer"`
}

func (s *Service) createResourceServer(ctx context.Context, in *resourceServer) (*resourceServerOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if in.Identifier == "" || in.Name == "" {
		return nil, invalidParam("Identifier and Name are required.")
	}
	if old, err := getObj[resourceServer](ctx, sc.db, in.UserPoolId, "resource-server", in.Identifier); err != nil || old != nil {
		if err != nil {
			return nil, err
		}
		return nil, invalidParam("%s already exists in user pool %s.", in.Identifier, in.UserPoolId)
	}
	return &resourceServerOutput{in}, putObj(ctx, sc.db, in.UserPoolId, "resource-server", in.Identifier, in)
}

type resourceServerKey struct {
	UserPoolId string `json:"UserPoolId"`
	Identifier string `json:"Identifier"`
}

func (s *Service) loadResourceServer(ctx context.Context, sc scope, poolID, identifier string) (*resourceServer, error) {
	rs, err := getObj[resourceServer](ctx, sc.db, poolID, "resource-server", identifier)
	if err != nil {
		return nil, err
	}
	if rs == nil {
		return nil, notFound("Resource server %s does not exist.", identifier)
	}
	return rs, nil
}

func (s *Service) describeResourceServer(ctx context.Context, in *resourceServerKey) (*resourceServerOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	rs, err := s.loadResourceServer(ctx, sc, in.UserPoolId, in.Identifier)
	return &resourceServerOutput{rs}, err
}

func (s *Service) updateResourceServer(ctx context.Context, in *resourceServer) (*resourceServerOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if _, err := s.loadResourceServer(ctx, sc, in.UserPoolId, in.Identifier); err != nil {
		return nil, err
	}
	return &resourceServerOutput{in}, putObj(ctx, sc.db, in.UserPoolId, "resource-server", in.Identifier, in)
}

func (s *Service) deleteResourceServer(ctx context.Context, in *resourceServerKey) (*struct{}, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if _, err := s.loadResourceServer(ctx, sc, in.UserPoolId, in.Identifier); err != nil {
		return nil, err
	}
	return &struct{}{}, delObj(ctx, sc.db, in.UserPoolId, "resource-server", in.Identifier)
}

type listResourceServersOutput struct {
	ResourceServers []resourceServer `json:"ResourceServers"`
	NextToken       string           `json:"NextToken,omitempty"`
}

func (s *Service) listResourceServers(ctx context.Context, in *listPageInput) (*listResourceServersOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	all, err := listObjs[resourceServer](ctx, sc.db, in.UserPoolId, "resource-server")
	if err != nil {
		return nil, err
	}
	page, next, err := paginate(all, in.MaxResults, in.NextToken)
	return &listResourceServersOutput{page, next}, err
}

// customScopes are the scopes a pool's resource servers define, as clients
// name them: "identifier/scope".
func (s *Service) customScopes(ctx context.Context, sc scope, poolID string) (map[string]bool, error) {
	servers, err := listObjs[resourceServer](ctx, sc.db, poolID, "resource-server")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, rs := range servers {
		for _, sco := range rs.Scopes {
			out[rs.Identifier+"/"+sco.ScopeName] = true
		}
	}
	return out, nil
}

// Domains.

type domainDescription struct {
	UserPoolId             string          `json:"UserPoolId,omitempty"`
	AWSAccountId           string          `json:"AWSAccountId,omitempty"`
	Domain                 string          `json:"Domain,omitempty"`
	S3Bucket               string          `json:"S3Bucket,omitempty"`
	CloudFrontDistribution string          `json:"CloudFrontDistribution,omitempty"`
	Version                string          `json:"Version,omitempty"`
	Status                 string          `json:"Status,omitempty"`
	CustomDomainConfig     json.RawMessage `json:"CustomDomainConfig,omitempty"`
	ManagedLoginVersion    int             `json:"ManagedLoginVersion,omitempty"`
}

type createDomainInput struct {
	Domain              string          `json:"Domain"`
	UserPoolId          string          `json:"UserPoolId"`
	ManagedLoginVersion int             `json:"ManagedLoginVersion"`
	CustomDomainConfig  json.RawMessage `json:"CustomDomainConfig"`
}

type createDomainOutput struct {
	ManagedLoginVersion int    `json:"ManagedLoginVersion,omitempty"`
	CloudFrontDomain    string `json:"CloudFrontDomain,omitempty"`
}

func (s *Service) createUserPoolDomain(ctx context.Context, in *createDomainInput) (*createDomainOutput, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if in.Domain == "" {
		return nil, invalidParam("1 validation error detected: Value '' at 'domain' failed to satisfy constraint: Member must have length greater than or equal to 1")
	}
	for _, account := range s.accounts(ctx) {
		other, err := s.scopeFor(account)
		if err != nil {
			return nil, err
		}
		if d, _, err := findObj[domainDescription](ctx, other.db, "domain", in.Domain); err != nil {
			return nil, err
		} else if d != nil {
			return nil, invalidParam("This domain name is already associated with another user pool.")
		}
	}
	d := &domainDescription{UserPoolId: p.Pool.Id, AWSAccountId: sc.account, Domain: in.Domain, Status: "ACTIVE",
		Version: "20130630", CustomDomainConfig: in.CustomDomainConfig, ManagedLoginVersion: in.ManagedLoginVersion}
	out := &createDomainOutput{ManagedLoginVersion: in.ManagedLoginVersion}
	if len(in.CustomDomainConfig) > 0 {
		d.CloudFrontDistribution = s.randString(idChars, 14) + ".cloudfront.net"
		out.CloudFrontDomain = d.CloudFrontDistribution
		p.Pool.CustomDomain = in.Domain
	} else {
		d.CloudFrontDistribution = fmt.Sprintf("%s.auth.%s.amazoncognito.com", in.Domain, p.region())
		d.S3Bucket = ""
		p.Pool.Domain = in.Domain
	}
	if err := putObj(ctx, sc.db, p.Pool.Id, "domain", in.Domain, d); err != nil {
		return nil, err
	}
	return out, putObj(ctx, sc.db, p.Pool.Id, "pool", p.Pool.Id, p)
}

func (s *Service) updateUserPoolDomain(ctx context.Context, in *createDomainInput) (*createDomainOutput, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	d, err := getObj[domainDescription](ctx, sc.db, p.Pool.Id, "domain", in.Domain)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, notFound("Domain %s doesn't exist for user pool %s.", in.Domain, in.UserPoolId)
	}
	if in.ManagedLoginVersion != 0 {
		d.ManagedLoginVersion = in.ManagedLoginVersion
	}
	if len(in.CustomDomainConfig) > 0 {
		d.CustomDomainConfig = in.CustomDomainConfig
	}
	return &createDomainOutput{ManagedLoginVersion: d.ManagedLoginVersion, CloudFrontDomain: d.CloudFrontDistribution},
		putObj(ctx, sc.db, p.Pool.Id, "domain", in.Domain, d)
}

type domainInput struct {
	Domain     string `json:"Domain"`
	UserPoolId string `json:"UserPoolId"`
}

type describeDomainOutput struct {
	DomainDescription *domainDescription `json:"DomainDescription"`
}

// describeUserPoolDomain answers an empty description for a domain that
// doesn't exist, as Cognito does.
func (s *Service) describeUserPoolDomain(ctx context.Context, in *domainInput) (*describeDomainOutput, error) {
	for _, account := range s.accounts(ctx) {
		sc, err := s.scopeFor(account)
		if err != nil {
			return nil, err
		}
		d, _, err := findObj[domainDescription](ctx, sc.db, "domain", in.Domain)
		if err != nil {
			return nil, err
		}
		if d != nil {
			return &describeDomainOutput{d}, nil
		}
	}
	return &describeDomainOutput{&domainDescription{}}, nil
}

func (s *Service) deleteUserPoolDomain(ctx context.Context, in *domainInput) (*struct{}, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	d, err := getObj[domainDescription](ctx, sc.db, p.Pool.Id, "domain", in.Domain)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, invalidParam("Domain %s doesn't exist for user pool %s.", in.Domain, in.UserPoolId)
	}
	if p.Pool.Domain == in.Domain {
		p.Pool.Domain = ""
	}
	if p.Pool.CustomDomain == in.Domain {
		p.Pool.CustomDomain = ""
	}
	if err := putObj(ctx, sc.db, p.Pool.Id, "pool", p.Pool.Id, p); err != nil {
		return nil, err
	}
	return &struct{}{}, delObj(ctx, sc.db, p.Pool.Id, "domain", in.Domain)
}

// Identity providers configure the hosted sign-in redirects and claim mappings.

type identityProvider struct {
	UserPoolId       string            `json:"UserPoolId"`
	ProviderName     string            `json:"ProviderName"`
	ProviderType     string            `json:"ProviderType"`
	ProviderDetails  map[string]string `json:"ProviderDetails,omitempty"`
	AttributeMapping map[string]string `json:"AttributeMapping,omitempty"`
	IdpIdentifiers   []string          `json:"IdpIdentifiers,omitempty"`
	LastModifiedDate protocol.Time     `json:"LastModifiedDate"`
	CreationDate     protocol.Time     `json:"CreationDate"`
}

type identityProviderOutput struct {
	IdentityProvider *identityProvider `json:"IdentityProvider"`
}

func (s *Service) createIdentityProvider(ctx context.Context, in *identityProvider) (*identityProviderOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if old, err := getObj[identityProvider](ctx, sc.db, in.UserPoolId, "idp", in.ProviderName); err != nil || old != nil {
		if err != nil {
			return nil, err
		}
		return nil, fail("DuplicateProviderException", "A provider with the name %s already exists.", in.ProviderName)
	}
	now := protocol.At(s.now())
	in.CreationDate, in.LastModifiedDate = now, now
	return &identityProviderOutput{in}, putObj(ctx, sc.db, in.UserPoolId, "idp", in.ProviderName, in)
}

type providerKey struct {
	UserPoolId   string `json:"UserPoolId"`
	ProviderName string `json:"ProviderName"`
}

func (s *Service) loadProvider(ctx context.Context, in *providerKey) (scope, *identityProvider, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return sc, nil, err
	}
	ip, err := getObj[identityProvider](ctx, sc.db, in.UserPoolId, "idp", in.ProviderName)
	if err == nil && ip == nil {
		err = notFound("Identity provider %s does not exist.", in.ProviderName)
	}
	return sc, ip, err
}

func (s *Service) describeIdentityProvider(ctx context.Context, in *providerKey) (*identityProviderOutput, error) {
	_, ip, err := s.loadProvider(ctx, in)
	return &identityProviderOutput{ip}, err
}

func (s *Service) updateIdentityProvider(ctx context.Context, in *identityProvider) (*identityProviderOutput, error) {
	sc, ip, err := s.loadProvider(ctx, &providerKey{in.UserPoolId, in.ProviderName})
	if err != nil {
		return nil, err
	}
	if in.ProviderDetails != nil {
		ip.ProviderDetails = in.ProviderDetails
	}
	if in.AttributeMapping != nil {
		ip.AttributeMapping = in.AttributeMapping
	}
	if in.IdpIdentifiers != nil {
		ip.IdpIdentifiers = in.IdpIdentifiers
	}
	ip.LastModifiedDate = protocol.At(s.now())
	return &identityProviderOutput{ip}, putObj(ctx, sc.db, in.UserPoolId, "idp", in.ProviderName, ip)
}

func (s *Service) deleteIdentityProvider(ctx context.Context, in *providerKey) (*struct{}, error) {
	sc, _, err := s.loadProvider(ctx, in)
	if err != nil {
		return nil, err
	}
	return &struct{}{}, delObj(ctx, sc.db, in.UserPoolId, "idp", in.ProviderName)
}

type providerDescription struct {
	ProviderName     string        `json:"ProviderName"`
	ProviderType     string        `json:"ProviderType"`
	LastModifiedDate protocol.Time `json:"LastModifiedDate"`
	CreationDate     protocol.Time `json:"CreationDate"`
}

type listProvidersOutput struct {
	Providers []providerDescription `json:"Providers"`
	NextToken string                `json:"NextToken,omitempty"`
}

func (s *Service) listIdentityProviders(ctx context.Context, in *listPageInput) (*listProvidersOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	all, err := listObjs[identityProvider](ctx, sc.db, in.UserPoolId, "idp")
	if err != nil {
		return nil, err
	}
	var out []providerDescription
	for _, ip := range all {
		out = append(out, providerDescription{ip.ProviderName, ip.ProviderType, ip.LastModifiedDate, ip.CreationDate})
	}
	page, next, err := paginate(out, in.MaxResults, in.NextToken)
	return &listProvidersOutput{page, next}, err
}

// Groups.

type group struct {
	GroupName        string        `json:"GroupName"`
	UserPoolId       string        `json:"UserPoolId"`
	Description      string        `json:"Description,omitempty"`
	RoleArn          string        `json:"RoleArn,omitempty"`
	Precedence       *int          `json:"Precedence,omitempty"`
	LastModifiedDate protocol.Time `json:"LastModifiedDate"`
	CreationDate     protocol.Time `json:"CreationDate"`
}

type groupOutput struct {
	Group *group `json:"Group"`
}

func (s *Service) createGroup(ctx context.Context, in *group) (*groupOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if in.GroupName == "" || len(in.GroupName) > 128 {
		return nil, invalidParam("1 validation error detected: Value '%s' at 'groupName' failed to satisfy constraint: Member must have length between 1 and 128", in.GroupName)
	}
	if in.Precedence != nil && *in.Precedence < 0 {
		return nil, invalidParam("1 validation error detected: Value '%d' at 'precedence' failed to satisfy constraint: Member must have value greater than or equal to 0", *in.Precedence)
	}
	if old, err := getObj[group](ctx, sc.db, in.UserPoolId, "group", in.GroupName); err != nil || old != nil {
		if err != nil {
			return nil, err
		}
		return nil, fail("GroupExistsException", "A group with the name %s already exists.", in.GroupName)
	}
	now := protocol.At(s.now())
	in.CreationDate, in.LastModifiedDate = now, now
	return &groupOutput{in}, putObj(ctx, sc.db, in.UserPoolId, "group", in.GroupName, in)
}

type groupKey struct {
	GroupName  string `json:"GroupName"`
	UserPoolId string `json:"UserPoolId"`
}

func (s *Service) loadGroup(ctx context.Context, sc scope, poolID, name string) (*group, error) {
	g, err := getObj[group](ctx, sc.db, poolID, "group", name)
	if err == nil && g == nil {
		err = notFound("Group not found.")
	}
	return g, err
}

func (s *Service) getGroup(ctx context.Context, in *groupKey) (*groupOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	g, err := s.loadGroup(ctx, sc, in.UserPoolId, in.GroupName)
	return &groupOutput{g}, err
}

// updateGroup changes the members the request names.
func (s *Service) updateGroup(ctx context.Context, in *group) (*groupOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	g, err := s.loadGroup(ctx, sc, in.UserPoolId, in.GroupName)
	if err != nil {
		return nil, err
	}
	if in.Description != "" {
		g.Description = in.Description
	}
	if in.RoleArn != "" {
		g.RoleArn = in.RoleArn
	}
	if in.Precedence != nil {
		g.Precedence = in.Precedence
	}
	g.LastModifiedDate = protocol.At(s.now())
	return &groupOutput{g}, putObj(ctx, sc.db, in.UserPoolId, "group", in.GroupName, g)
}

func (s *Service) deleteGroup(ctx context.Context, in *groupKey) (*struct{}, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if _, err := s.loadGroup(ctx, sc, in.UserPoolId, in.GroupName); err != nil {
		return nil, err
	}
	if _, err := sc.db.ExecContext(ctx, `DELETE FROM cognito_members WHERE pool_id = ? AND group_name = ?`, in.UserPoolId, in.GroupName); err != nil {
		return nil, err
	}
	return &struct{}{}, delObj(ctx, sc.db, in.UserPoolId, "group", in.GroupName)
}

type listGroupsInput struct {
	UserPoolId string `json:"UserPoolId"`
	Limit      int    `json:"Limit"`
	NextToken  string `json:"NextToken"`
}

type listGroupsOutput struct {
	Groups    []group `json:"Groups"`
	NextToken string  `json:"NextToken,omitempty"`
}

func (s *Service) listGroups(ctx context.Context, in *listGroupsInput) (*listGroupsOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	all, err := listObjs[group](ctx, sc.db, in.UserPoolId, "group")
	if err != nil {
		return nil, err
	}
	page, next, err := paginate(all, in.Limit, in.NextToken)
	return &listGroupsOutput{page, next}, err
}

// groupsOf lists the groups a user is in, lowest precedence number first
// and groups without one last, as Cognito orders them.
func (s *Service) groupsOf(ctx context.Context, sc scope, poolID, username string) ([]group, error) {
	rows, err := sc.db.QueryContext(ctx, `SELECT group_name FROM cognito_members WHERE pool_id = ? AND username = ?`, poolID, username)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	var out []group
	for _, n := range names {
		g, err := getObj[group](ctx, sc.db, poolID, "group", n)
		if err != nil {
			return nil, err
		}
		if g != nil {
			out = append(out, *g)
		}
	}
	slices.SortFunc(out, func(a, b group) int {
		pa, pb := 1<<30, 1<<30
		if a.Precedence != nil {
			pa = *a.Precedence
		}
		if b.Precedence != nil {
			pb = *b.Precedence
		}
		if pa != pb {
			return pa - pb
		}
		return strings.Compare(a.GroupName, b.GroupName)
	})
	return out, nil
}

func (s *Service) registerResources() {
	protocol.Register(s.table, "CreateResourceServer", s.createResourceServer)
	protocol.Register(s.table, "DescribeResourceServer", s.describeResourceServer)
	protocol.Register(s.table, "UpdateResourceServer", s.updateResourceServer)
	protocol.Register(s.table, "DeleteResourceServer", s.deleteResourceServer)
	protocol.Register(s.table, "ListResourceServers", s.listResourceServers)
	protocol.Register(s.table, "CreateUserPoolDomain", s.createUserPoolDomain)
	protocol.Register(s.table, "DescribeUserPoolDomain", s.describeUserPoolDomain)
	protocol.Register(s.table, "UpdateUserPoolDomain", s.updateUserPoolDomain)
	protocol.Register(s.table, "DeleteUserPoolDomain", s.deleteUserPoolDomain)
	protocol.Register(s.table, "CreateIdentityProvider", s.createIdentityProvider)
	protocol.Register(s.table, "DescribeIdentityProvider", s.describeIdentityProvider)
	protocol.Register(s.table, "UpdateIdentityProvider", s.updateIdentityProvider)
	protocol.Register(s.table, "DeleteIdentityProvider", s.deleteIdentityProvider)
	protocol.Register(s.table, "ListIdentityProviders", s.listIdentityProviders)
}

func (s *Service) registerGroups() {
	protocol.Register(s.table, "CreateGroup", s.createGroup)
	protocol.Register(s.table, "GetGroup", s.getGroup)
	protocol.Register(s.table, "UpdateGroup", s.updateGroup)
	protocol.Register(s.table, "DeleteGroup", s.deleteGroup)
	protocol.Register(s.table, "ListGroups", s.listGroups)
}
