package iam

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// InstanceProfile is IAM's InstanceProfile shape.
type InstanceProfile struct {
	Path                string        `json:"Path"`
	InstanceProfileName string        `json:"InstanceProfileName"`
	InstanceProfileId   string        `json:"InstanceProfileId"`
	Arn                 string        `json:"Arn"`
	CreateDate          protocol.Time `json:"CreateDate"`
	Roles               []Role        `json:"Roles"`
	Tags                []Tag         `json:"Tags,omitempty"`
}

type profileRec struct {
	Profile InstanceProfile `json:"profile"` // Roles empty; filled from the names below
	Roles   []string        `json:"roles,omitempty"`
}

func (s *Service) profileOut(ctx context.Context, q querier, p profileRec) (InstanceProfile, error) {
	out := p.Profile
	out.Roles = []Role{}
	for _, name := range p.Roles {
		var r roleRec
		if err := getIn(ctx, q, kindRole, name, &r); err != nil {
			continue
		}
		out.Roles = append(out.Roles, r.out())
	}
	return out, nil
}

type profileIn struct {
	InstanceProfileName string `json:"InstanceProfileName"`
	Path                string `json:"Path"`
	Tags                []Tag  `json:"Tags"`
	RoleName            string `json:"RoleName"`
}

type profileOut struct {
	InstanceProfile InstanceProfile `json:"InstanceProfile"`
}

type listProfilesIn struct {
	PathPrefix string `json:"PathPrefix"`
	RoleName   string `json:"RoleName"`
	pageIn
}

type listProfilesOut struct {
	InstanceProfiles []InstanceProfile `json:"InstanceProfiles"`
	pageOut
}

type untagProfileIn struct {
	InstanceProfileName string   `json:"InstanceProfileName"`
	TagKeys             []string `json:"TagKeys"`
}

type listProfileTagsIn struct {
	InstanceProfileName string `json:"InstanceProfileName"`
	pageIn
}

func (s *Service) registerProfiles() {
	t := s.table
	protocol.Register(t, "CreateInstanceProfile", func(ctx context.Context, in *profileIn) (*profileOut, error) {
		if err := checkName("InstanceProfileName", in.InstanceProfileName, 128); err != nil {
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
		var rec profileRec
		err = s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			rec = profileRec{Profile: InstanceProfile{Path: path, InstanceProfileName: in.InstanceProfileName,
				InstanceProfileId: awslocal.NewID("AIPA"), Arn: arn(c.Account, "instance-profile", path, in.InstanceProfileName),
				CreateDate: s.stamp(), Tags: tags}}
			return insert(ctx, tx, kindProfile, in.InstanceProfileName, &rec)
		})
		rec.Profile.Roles = []Role{}
		return &profileOut{InstanceProfile: rec.Profile}, err
	})
	protocol.Register(t, "GetInstanceProfile", func(ctx context.Context, in *profileIn) (*profileOut, error) {
		p, c, err := read[profileRec](s, ctx, kindProfile, in.InstanceProfileName)
		if err != nil {
			return nil, err
		}
		db, err := s.dbs.For(c.Account)
		if err != nil {
			return nil, err
		}
		out, err := s.profileOut(ctx, db, *p)
		return &profileOut{InstanceProfile: out}, err
	})
	protocol.Register(t, "DeleteInstanceProfile", func(ctx context.Context, in *profileIn) (*struct{}, error) {
		return nil, s.tx(ctx, func(tx *sql.Tx, _ protocol.Caller) error {
			var p profileRec
			if err := getIn(ctx, tx, kindProfile, in.InstanceProfileName, &p); err != nil {
				return err
			}
			if len(p.Roles) > 0 {
				return deleteConflict("Cannot delete entity, must remove roles from instance profile first.")
			}
			return remove(ctx, tx, kindProfile, in.InstanceProfileName)
		})
	})
	listProfiles := func(ctx context.Context, in *listProfilesIn) (*listProfilesOut, error) {
		ps, c, err := list[profileRec](s, ctx, kindProfile)
		if err != nil {
			return nil, err
		}
		db, err := s.dbs.For(c.Account)
		if err != nil {
			return nil, err
		}
		if in.RoleName != "" {
			var r roleRec
			if err := getIn(ctx, db, kindRole, in.RoleName, &r); err != nil {
				return nil, err
			}
		}
		ps = pathPrefixed(ps, in.PathPrefix, func(p profileRec) string { return p.Profile.Path })
		var out []InstanceProfile
		for _, p := range ps {
			if in.RoleName != "" && !slices.ContainsFunc(p.Roles, func(n string) bool { return strings.EqualFold(n, in.RoleName) }) {
				continue
			}
			o, err := s.profileOut(ctx, db, p)
			if err != nil {
				return nil, err
			}
			o.Tags = nil
			out = append(out, o)
		}
		items, po, err := page(out, in.pageIn)
		return &listProfilesOut{InstanceProfiles: items, pageOut: po}, err
	}
	protocol.Register(t, "ListInstanceProfiles", listProfiles)
	protocol.Register(t, "ListInstanceProfilesForRole", listProfiles)
	protocol.Register(t, "AddRoleToInstanceProfile", func(ctx context.Context, in *profileIn) (*struct{}, error) {
		return nil, update(s, ctx, kindProfile, in.InstanceProfileName, func(p *profileRec, tx *sql.Tx, _ protocol.Caller) error {
			var r roleRec
			if err := getIn(ctx, tx, kindRole, in.RoleName, &r); err != nil {
				return err
			}
			if len(p.Roles) > 0 {
				return protocol.Conflict("LimitExceeded", "Cannot exceed quota for InstanceSessionsPerInstanceProfile: 1")
			}
			p.Roles = []string{r.Role.RoleName}
			return nil
		})
	})
	protocol.Register(t, "RemoveRoleFromInstanceProfile", func(ctx context.Context, in *profileIn) (*struct{}, error) {
		return nil, update(s, ctx, kindProfile, in.InstanceProfileName, func(p *profileRec, _ *sql.Tx, _ protocol.Caller) error {
			i := slices.IndexFunc(p.Roles, func(n string) bool { return strings.EqualFold(n, in.RoleName) })
			if i < 0 {
				return protocol.NotFound("NoSuchEntity", "The role with name %s cannot be found in instance profile %s.", in.RoleName, in.InstanceProfileName)
			}
			p.Roles = slices.Delete(p.Roles, i, i+1)
			return nil
		})
	})
	protocol.Register(t, "TagInstanceProfile", func(ctx context.Context, in *profileIn) (*struct{}, error) {
		return nil, update(s, ctx, kindProfile, in.InstanceProfileName, func(p *profileRec, _ *sql.Tx, _ protocol.Caller) (err error) {
			p.Profile.Tags, err = addTags(p.Profile.Tags, in.Tags)
			return err
		})
	})
	protocol.Register(t, "UntagInstanceProfile", func(ctx context.Context, in *untagProfileIn) (*struct{}, error) {
		return nil, update(s, ctx, kindProfile, in.InstanceProfileName, func(p *profileRec, _ *sql.Tx, _ protocol.Caller) error {
			p.Profile.Tags = removeTags(p.Profile.Tags, in.TagKeys)
			return nil
		})
	})
	protocol.Register(t, "ListInstanceProfileTags", func(ctx context.Context, in *listProfileTagsIn) (*listTagsOut, error) {
		p, _, err := read[profileRec](s, ctx, kindProfile, in.InstanceProfileName)
		if err != nil {
			return nil, err
		}
		items, po, err := page(p.Profile.Tags, in.pageIn)
		return &listTagsOut{Tags: items, pageOut: po}, err
	})
}

// OIDC providers are keyed by their URL without the scheme, which is also
// how their ARN names them.
type oidcRec struct {
	Url            string        `json:"Url"`
	ClientIDList   []string      `json:"ClientIDList"`
	ThumbprintList []string      `json:"ThumbprintList"`
	CreateDate     protocol.Time `json:"CreateDate"`
	Tags           []Tag         `json:"Tags,omitempty"`
}

type oidcIn struct {
	Url                      string   `json:"Url"`
	OpenIDConnectProviderArn string   `json:"OpenIDConnectProviderArn"`
	ClientIDList             []string `json:"ClientIDList"`
	ThumbprintList           []string `json:"ThumbprintList"`
	ClientID                 string   `json:"ClientID"`
	Tags                     []Tag    `json:"Tags"`
	TagKeys                  []string `json:"TagKeys"`
}

type createOIDCOut struct {
	OpenIDConnectProviderArn string `json:"OpenIDConnectProviderArn"`
	Tags                     []Tag  `json:"Tags,omitempty"`
}

type oidcEntry struct {
	Arn string `json:"Arn"`
}

type listOIDCOut struct {
	OpenIDConnectProviderList []oidcEntry `json:"OpenIDConnectProviderList"`
}

type listOIDCTagsIn struct {
	OpenIDConnectProviderArn string `json:"OpenIDConnectProviderArn"`
	pageIn
}

func oidcKey(u string) string {
	return strings.TrimSuffix(strings.TrimPrefix(u, "https://"), "/")
}

func oidcName(c protocol.Caller, a string) (string, error) {
	prefix := "arn:aws:iam::" + c.Account + ":oidc-provider/"
	name, ok := strings.CutPrefix(a, prefix)
	if !ok || name == "" {
		return "", protocol.Invalid("%q isn't an OpenIDConnect provider ARN in account %s.", a, c.Account)
	}
	return name, nil
}

func (s *Service) updateOIDC(ctx context.Context, a string, f func(*oidcRec) error) error {
	name, err := oidcName(protocol.CallerFrom(ctx), a)
	if err != nil {
		return err
	}
	return update(s, ctx, kindOIDC, name, func(r *oidcRec, _ *sql.Tx, _ protocol.Caller) error { return f(r) })
}

// SetLocalOIDCIssuer recognizes emulator-hosted issuers whose URLs include a port.
func (s *Service) SetLocalOIDCIssuer(match func(string) bool) { s.localOIDCIssuer = match }

func (s *Service) registerOIDC() {
	t := s.table
	protocol.Register(t, "CreateOpenIDConnectProvider", func(ctx context.Context, in *oidcIn) (*createOIDCOut, error) {
		if !strings.HasPrefix(in.Url, "https://") {
			return nil, protocol.Invalid("Url must start with https://.")
		}
		tags, err := addTags(nil, in.Tags)
		if err != nil {
			return nil, err
		}
		key := oidcKey(in.Url)
		var out createOIDCOut
		err = s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			rec := oidcRec{Url: key, ClientIDList: in.ClientIDList, ThumbprintList: in.ThumbprintList, CreateDate: s.stamp(), Tags: tags}
			out = createOIDCOut{OpenIDConnectProviderArn: "arn:aws:iam::" + c.Account + ":oidc-provider/" + key, Tags: tags}
			return insert(ctx, tx, kindOIDC, key, &rec)
		})
		return &out, err
	})
	protocol.Register(t, "GetOpenIDConnectProvider", func(ctx context.Context, in *oidcIn) (*oidcRec, error) {
		name, err := oidcName(protocol.CallerFrom(ctx), in.OpenIDConnectProviderArn)
		if err != nil {
			return nil, err
		}
		r, _, err := read[oidcRec](s, ctx, kindOIDC, name)
		if err == nil && s.localOIDCIssuer != nil && s.localOIDCIssuer("https://"+r.Url) {
			r.Url = "https://" + r.Url
		}
		return r, err
	})
	protocol.Register(t, "DeleteOpenIDConnectProvider", func(ctx context.Context, in *oidcIn) (*struct{}, error) {
		return nil, s.tx(ctx, func(tx *sql.Tx, c protocol.Caller) error {
			name, err := oidcName(c, in.OpenIDConnectProviderArn)
			if err != nil {
				return err
			}
			if !exists(ctx, tx, kindOIDC, name) {
				return noSuch(kindOIDC, in.OpenIDConnectProviderArn)
			}
			return remove(ctx, tx, kindOIDC, name)
		})
	})
	protocol.Register(t, "ListOpenIDConnectProviders", func(ctx context.Context, _ *struct{}) (*listOIDCOut, error) {
		rs, c, err := list[oidcRec](s, ctx, kindOIDC)
		if err != nil {
			return nil, err
		}
		out := &listOIDCOut{OpenIDConnectProviderList: []oidcEntry{}}
		for _, r := range rs {
			out.OpenIDConnectProviderList = append(out.OpenIDConnectProviderList, oidcEntry{Arn: "arn:aws:iam::" + c.Account + ":oidc-provider/" + r.Url})
		}
		return out, nil
	})
	protocol.Register(t, "UpdateOpenIDConnectProviderThumbprint", func(ctx context.Context, in *oidcIn) (*struct{}, error) {
		return nil, s.updateOIDC(ctx, in.OpenIDConnectProviderArn, func(r *oidcRec) error {
			r.ThumbprintList = in.ThumbprintList
			return nil
		})
	})
	protocol.Register(t, "AddClientIDToOpenIDConnectProvider", func(ctx context.Context, in *oidcIn) (*struct{}, error) {
		return nil, s.updateOIDC(ctx, in.OpenIDConnectProviderArn, func(r *oidcRec) error {
			if !slices.Contains(r.ClientIDList, in.ClientID) {
				r.ClientIDList = append(r.ClientIDList, in.ClientID)
			}
			return nil
		})
	})
	protocol.Register(t, "RemoveClientIDFromOpenIDConnectProvider", func(ctx context.Context, in *oidcIn) (*struct{}, error) {
		return nil, s.updateOIDC(ctx, in.OpenIDConnectProviderArn, func(r *oidcRec) error {
			r.ClientIDList = slices.DeleteFunc(r.ClientIDList, func(id string) bool { return id == in.ClientID })
			return nil
		})
	})
	protocol.Register(t, "TagOpenIDConnectProvider", func(ctx context.Context, in *oidcIn) (*struct{}, error) {
		return nil, s.updateOIDC(ctx, in.OpenIDConnectProviderArn, func(r *oidcRec) (err error) {
			r.Tags, err = addTags(r.Tags, in.Tags)
			return err
		})
	})
	protocol.Register(t, "UntagOpenIDConnectProvider", func(ctx context.Context, in *oidcIn) (*struct{}, error) {
		return nil, s.updateOIDC(ctx, in.OpenIDConnectProviderArn, func(r *oidcRec) error {
			r.Tags = removeTags(r.Tags, in.TagKeys)
			return nil
		})
	})
	protocol.Register(t, "ListOpenIDConnectProviderTags", func(ctx context.Context, in *listOIDCTagsIn) (*listTagsOut, error) {
		name, err := oidcName(protocol.CallerFrom(ctx), in.OpenIDConnectProviderArn)
		if err != nil {
			return nil, err
		}
		r, _, err := read[oidcRec](s, ctx, kindOIDC, name)
		if err != nil {
			return nil, err
		}
		items, po, err := page(r.Tags, in.pageIn)
		return &listTagsOut{Tags: items, pageOut: po}, err
	})
}

// PasswordPolicy is the account's password policy, stored as set.
type PasswordPolicy struct {
	MinimumPasswordLength      int  `json:"MinimumPasswordLength"`
	RequireSymbols             bool `json:"RequireSymbols"`
	RequireNumbers             bool `json:"RequireNumbers"`
	RequireUppercaseCharacters bool `json:"RequireUppercaseCharacters"`
	RequireLowercaseCharacters bool `json:"RequireLowercaseCharacters"`
	AllowUsersToChangePassword bool `json:"AllowUsersToChangePassword"`
	ExpirePasswords            bool `json:"ExpirePasswords"`
	MaxPasswordAge             int  `json:"MaxPasswordAge,omitempty"`
	PasswordReusePrevention    int  `json:"PasswordReusePrevention,omitempty"`
	HardExpiry                 bool `json:"HardExpiry"`
}

type accountRec struct {
	Aliases        []string        `json:"aliases,omitempty"`
	PasswordPolicy *PasswordPolicy `json:"password_policy,omitempty"`
}

type aliasIn struct {
	AccountAlias string `json:"AccountAlias"`
}

type listAliasesOut struct {
	AccountAliases []string `json:"AccountAliases"`
	pageOut
}

type passwordPolicyOut struct {
	PasswordPolicy PasswordPolicy `json:"PasswordPolicy"`
}

type accountSummaryOut struct {
	SummaryMap map[string]int `json:"SummaryMap"`
}

// updateAccount changes the account row, creating it on first use.
func (s *Service) updateAccount(ctx context.Context, f func(*accountRec) error) error {
	return s.tx(ctx, func(tx *sql.Tx, _ protocol.Caller) error {
		var a accountRec
		if err := getIn(ctx, tx, kindAccount, "account", &a); err != nil && protocol.AsError(err).Code != "NoSuchEntity" {
			return err
		}
		if err := f(&a); err != nil {
			return err
		}
		return put(ctx, tx, kindAccount, "account", &a)
	})
}

func (s *Service) readAccount(ctx context.Context) (accountRec, error) {
	a, _, err := read[accountRec](s, ctx, kindAccount, "account")
	if err != nil {
		if protocol.AsError(err).Code == "NoSuchEntity" {
			return accountRec{}, nil
		}
		return accountRec{}, err
	}
	return *a, nil
}

func (s *Service) registerAccount() {
	t := s.table
	protocol.Register(t, "CreateAccountAlias", func(ctx context.Context, in *aliasIn) (*struct{}, error) {
		if in.AccountAlias == "" {
			return nil, protocol.Invalid("AccountAlias is required.")
		}
		return nil, s.updateAccount(ctx, func(a *accountRec) error {
			a.Aliases = []string{in.AccountAlias} // an account has at most one
			return nil
		})
	})
	protocol.Register(t, "DeleteAccountAlias", func(ctx context.Context, in *aliasIn) (*struct{}, error) {
		return nil, s.updateAccount(ctx, func(a *accountRec) error {
			if !slices.Contains(a.Aliases, in.AccountAlias) {
				return protocol.NotFound("NoSuchEntity", "The account alias %s cannot be found.", in.AccountAlias)
			}
			a.Aliases = nil
			return nil
		})
	})
	protocol.Register(t, "ListAccountAliases", func(ctx context.Context, in *pageIn) (*listAliasesOut, error) {
		a, err := s.readAccount(ctx)
		if err != nil {
			return nil, err
		}
		items, po, err := page(a.Aliases, *in)
		return &listAliasesOut{AccountAliases: items, pageOut: po}, err
	})
	protocol.Register(t, "UpdateAccountPasswordPolicy", func(ctx context.Context, in *PasswordPolicy) (*struct{}, error) {
		if in.MinimumPasswordLength == 0 {
			in.MinimumPasswordLength = 6
		}
		return nil, s.updateAccount(ctx, func(a *accountRec) error {
			p := *in
			p.ExpirePasswords = p.MaxPasswordAge > 0
			a.PasswordPolicy = &p
			return nil
		})
	})
	protocol.Register(t, "GetAccountPasswordPolicy", func(ctx context.Context, _ *struct{}) (*passwordPolicyOut, error) {
		a, err := s.readAccount(ctx)
		if err != nil {
			return nil, err
		}
		if a.PasswordPolicy == nil {
			return nil, protocol.NotFound("NoSuchEntity", "The Password Policy with domain name %s cannot be found.", protocol.CallerFrom(ctx).Account)
		}
		return &passwordPolicyOut{PasswordPolicy: *a.PasswordPolicy}, nil
	})
	protocol.Register(t, "DeleteAccountPasswordPolicy", func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		return nil, s.updateAccount(ctx, func(a *accountRec) error {
			if a.PasswordPolicy == nil {
				return protocol.NotFound("NoSuchEntity", "The account policy with name PasswordPolicy cannot be found.")
			}
			a.PasswordPolicy = nil
			return nil
		})
	})
	protocol.Register(t, "GetAccountSummary", func(ctx context.Context, _ *struct{}) (*accountSummaryOut, error) {
		c := protocol.CallerFrom(ctx)
		db, err := s.dbs.For(c.Account)
		if err != nil {
			return nil, err
		}
		count := func(kind string) int {
			var n int
			db.QueryRowContext(ctx, `SELECT COUNT(*) FROM iam_entities WHERE kind = ?`, kind).Scan(&n)
			return n
		}
		return &accountSummaryOut{SummaryMap: map[string]int{
			"Users": count(kindUser), "Groups": count(kindGroup), "Roles": count(kindRole),
			"Policies": count(kindPolicy), "InstanceProfiles": count(kindProfile),
			"UsersQuota": 5000, "GroupsQuota": 300, "RolesQuota": 1000, "PoliciesQuota": 1500,
			"AccessKeysPerUserQuota": 2, "AttachedPoliciesPerRoleQuota": 10,
		}}, nil
	})
}

// OIDCClientIDs reads the audiences configured for an account's OIDC provider.
func (s *Service) OIDCClientIDs(ctx context.Context, account, provider string) ([]string, error) {
	db, err := s.dbs.For(account)
	if err != nil {
		return nil, err
	}
	var rec oidcRec
	err = getIn(ctx, db, kindOIDC, provider, &rec)
	return rec.ClientIDList, err
}

// ResolveInstanceProfile returns a profile and its current roles for EC2.
func (s *Service) ResolveInstanceProfile(ctx context.Context, account, nameOrARN string) (InstanceProfile, error) {
	name := nameOrARN
	isARN := strings.HasPrefix(nameOrARN, "arn:")
	if isARN {
		name = nameOrARN[strings.LastIndex(nameOrARN, "/")+1:]
	}
	db, err := s.dbs.For(account)
	if err != nil {
		return InstanceProfile{}, err
	}
	var rec profileRec
	if err := getIn(ctx, db, kindProfile, name, &rec); err != nil {
		return InstanceProfile{}, err
	}
	if isARN && rec.Profile.Arn != nameOrARN {
		return InstanceProfile{}, protocol.NotFound("NoSuchEntity", "Instance profile %s was not found.", nameOrARN)
	}
	return s.profileOut(ctx, db, rec)
}
