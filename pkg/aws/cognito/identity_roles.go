package cognito

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
	"github.com/6cclab/stackyard/pkg/aws/sts"
)

type mappingRule struct {
	Claim     string `json:"Claim"`
	MatchType string `json:"MatchType"`
	Value     string `json:"Value"`
	RoleARN   string `json:"RoleARN"`
}

type roleMapping struct {
	Type                    string `json:"Type"`
	AmbiguousRoleResolution string `json:"AmbiguousRoleResolution,omitempty"`
	RulesConfiguration      *struct {
		Rules []mappingRule `json:"Rules"`
	} `json:"RulesConfiguration,omitempty"`
}

// poolRoles is what SetIdentityPoolRoles stores.
type poolRoles struct {
	IdentityPoolId string                 `json:"IdentityPoolId,omitempty"`
	Roles          map[string]string      `json:"Roles,omitempty"`
	RoleMappings   map[string]roleMapping `json:"RoleMappings,omitempty"`
}

func (i *Identity) setIdentityPoolRoles(ctx context.Context, in *poolRoles) (*struct{}, error) {
	sc, p, err := i.callerPool(ctx, in.IdentityPoolId)
	if err != nil {
		return nil, err
	}
	for k, arn := range in.Roles {
		if k != "authenticated" && k != "unauthenticated" {
			return nil, invalidParam("Roles can only be keyed authenticated or unauthenticated, not %q.", k)
		}
		if !strings.HasPrefix(arn, "arn:aws:iam::") || !strings.Contains(arn, ":role/") {
			return nil, invalidParam("Invalid role ARN: %s", arn)
		}
	}
	for k, m := range in.RoleMappings {
		switch m.Type {
		case "Token":
		case "Rules":
			if m.RulesConfiguration == nil || len(m.RulesConfiguration.Rules) == 0 {
				return nil, invalidParam("RulesConfiguration is required for the Rules mapping of %s.", k)
			}
			for _, r := range m.RulesConfiguration.Rules {
				if !slices.Contains([]string{"Equals", "Contains", "StartsWith", "NotEqual"}, r.MatchType) {
					return nil, invalidParam("Invalid MatchType %q.", r.MatchType)
				}
			}
		default:
			return nil, invalidParam("Invalid role mapping type %q for %s.", m.Type, k)
		}
		if m.AmbiguousRoleResolution != "" && m.AmbiguousRoleResolution != "AuthenticatedRole" && m.AmbiguousRoleResolution != "Deny" {
			return nil, invalidParam("Invalid AmbiguousRoleResolution %q.", m.AmbiguousRoleResolution)
		}
	}
	in.IdentityPoolId = ""
	return &struct{}{}, putObj(ctx, sc.db, p.IdentityPoolId, "identity-roles", p.IdentityPoolId, in)
}

func (i *Identity) getIdentityPoolRoles(ctx context.Context, in *identityPoolIDInput) (*poolRoles, error) {
	sc, p, err := i.callerPool(ctx, in.IdentityPoolId)
	if err != nil {
		return nil, err
	}
	r, err := i.loadRoles(ctx, sc, p.IdentityPoolId)
	if err != nil {
		return nil, err
	}
	r.IdentityPoolId = p.IdentityPoolId
	return r, nil
}

func (i *Identity) loadRoles(ctx context.Context, sc scope, poolID string) (*poolRoles, error) {
	r, err := getObj[poolRoles](ctx, sc.db, poolID, "identity-roles", poolID)
	if err != nil {
		return nil, err
	}
	if r == nil {
		r = &poolRoles{}
	}
	return r, nil
}

type credentialsInput struct {
	IdentityId    string            `json:"IdentityId"`
	Logins        map[string]string `json:"Logins"`
	CustomRoleArn string            `json:"CustomRoleArn"`
}

type identityCredentials struct {
	AccessKeyId  string        `json:"AccessKeyId"`
	SecretKey    string        `json:"SecretKey"`
	SessionToken string        `json:"SessionToken"`
	Expiration   protocol.Time `json:"Expiration"`
}

type credentialsOutput struct {
	IdentityId  string               `json:"IdentityId"`
	Credentials *identityCredentials `json:"Credentials"`
}

// ruleMatches applies one rule to a login's claims. A list claim, like
// cognito:groups, matches when any member does.
func ruleMatches(r mappingRule, claims map[string]any) bool {
	var values []string
	switch v := claims[r.Claim].(type) {
	case string:
		values = []string{v}
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok {
				values = append(values, s)
			}
		}
	}
	for _, v := range values {
		switch r.MatchType {
		case "Equals":
			if v == r.Value {
				return true
			}
		case "Contains":
			if strings.Contains(v, r.Value) {
				return true
			}
		case "StartsWith":
			if strings.HasPrefix(v, r.Value) {
				return true
			}
		}
	}
	return r.MatchType == "NotEqual" && len(values) > 0 && !slices.Contains(values, r.Value)
}

// chooseRole picks the IAM role an authenticated identity acts as, from the
// pool's role mappings and the claims of its logins, falling back to the
// authenticated role.
func chooseRole(roles *poolRoles, mappings map[string]map[string]any, p *identityPool, identityID string) (string, error) {
	denied := notAuthorized("Access to Identity '%s' is forbidden.", identityID)
	fallback := func(m roleMapping) (string, error) {
		if m.AmbiguousRoleResolution == "Deny" {
			return "", denied
		}
		return roles.Roles["authenticated"], nil
	}
	for _, key := range sortedKeys(mappings) {
		m, ok := roles.RoleMappings[key]
		if !ok {
			continue
		}
		claims := mappings[key]
		switch m.Type {
		case "Token":
			if arn := strOf(claims["cognito:preferred_role"]); arn != "" {
				return arn, nil
			}
			if list := stringList(claims["cognito:roles"]); len(list) == 1 {
				return list[0], nil
			}
			return fallback(m)
		case "Rules":
			if m.RulesConfiguration != nil {
				for _, r := range m.RulesConfiguration.Rules {
					if ruleMatches(r, claims) {
						return r.RoleARN, nil
					}
				}
			}
			return fallback(m)
		}
	}
	return roles.Roles["authenticated"], nil
}

func (i *Identity) getCredentialsForIdentity(ctx context.Context, in *credentialsInput) (*credentialsOutput, error) {
	sc, rec, p, err := i.findIdentity(ctx, in.IdentityId)
	if err != nil {
		return nil, err
	}
	roles, err := i.loadRoles(ctx, sc, p.IdentityPoolId)
	if err != nil {
		return nil, err
	}
	var role string
	if len(in.Logins) == 0 {
		if !p.AllowUnauthenticatedIdentities {
			return nil, notAuthorized("Unauthenticated access is not supported for this identity pool.")
		}
		role = roles.Roles["unauthenticated"]
	} else {
		mappings := map[string]map[string]any{}
		for _, provider := range sortedKeys(in.Logins) {
			_, clientID, claims, err := i.loginSubject(ctx, p, provider, in.Logins[provider])
			if err != nil {
				return nil, err
			}
			mappings[provider+":"+clientID] = claims
		}
		if role, err = chooseRole(roles, mappings, p, rec.IdentityId); err != nil {
			return nil, err
		}
		if role == "" && in.CustomRoleArn != "" {
			role = in.CustomRoleArn
		}
	}
	if role == "" {
		return nil, fail("InvalidIdentityPoolConfigurationException", "Invalid identity pool configuration. Check assigned IAM roles for this pool.")
	}
	ctx = sts.WithCognitoIdentity(ctx, p.IdentityPoolId, rec.IdentityId, len(in.Logins) > 0)
	key, secret, token, expires, err := i.creds.IssueRoleCredentials(ctx, role, "CognitoIdentityCredentials", time.Hour)
	if err != nil {
		return nil, err
	}
	rec.Modified = protocol.At(i.idp.now())
	if err := putObj(ctx, sc.db, p.IdentityPoolId, "identity", rec.IdentityId, rec); err != nil {
		return nil, err
	}
	return &credentialsOutput{rec.IdentityId, &identityCredentials{key, secret, token, protocol.At(expires)}}, nil
}

type listIdentitiesInput struct {
	IdentityPoolId string `json:"IdentityPoolId"`
	MaxResults     int    `json:"MaxResults"`
	NextToken      string `json:"NextToken"`
	HideDisabled   bool   `json:"HideDisabled"`
}

type identityDescription struct {
	IdentityId       string        `json:"IdentityId"`
	Logins           []string      `json:"Logins"`
	CreationDate     protocol.Time `json:"CreationDate"`
	LastModifiedDate protocol.Time `json:"LastModifiedDate"`
}

type listIdentitiesOutput struct {
	IdentityPoolId string                `json:"IdentityPoolId"`
	Identities     []identityDescription `json:"Identities"`
	NextToken      string                `json:"NextToken,omitempty"`
}

func (r *identityRecord) description() identityDescription {
	return identityDescription{r.IdentityId, nonNil(r.Logins), r.Created, r.Modified}
}

func (i *Identity) listIdentities(ctx context.Context, in *listIdentitiesInput) (*listIdentitiesOutput, error) {
	sc, p, err := i.callerPool(ctx, in.IdentityPoolId)
	if err != nil {
		return nil, err
	}
	if in.MaxResults < 1 || in.MaxResults > 60 {
		return nil, invalidParam("1 validation error detected: Value '%d' at 'maxResults' failed to satisfy constraint: Member must have value between 1 and 60", in.MaxResults)
	}
	all, err := listObjs[identityRecord](ctx, sc.db, p.IdentityPoolId, "identity")
	if err != nil {
		return nil, err
	}
	var out []identityDescription
	for _, r := range all {
		out = append(out, r.description())
	}
	page, next, err := paginate(out, in.MaxResults, in.NextToken)
	return &listIdentitiesOutput{p.IdentityPoolId, page, next}, err
}

type identityIDInput struct {
	IdentityId string `json:"IdentityId"`
}

func (i *Identity) describeIdentity(ctx context.Context, in *identityIDInput) (*identityDescription, error) {
	_, rec, _, err := i.findIdentity(ctx, in.IdentityId)
	if err != nil {
		return nil, err
	}
	d := rec.description()
	return &d, nil
}

type deleteIdentitiesInput struct {
	IdentityIdsToDelete []string `json:"IdentityIdsToDelete"`
}

type unprocessedIdentity struct {
	IdentityId string `json:"IdentityId"`
	ErrorCode  string `json:"ErrorCode"`
}

type deleteIdentitiesOutput struct {
	UnprocessedIdentityIds []unprocessedIdentity `json:"UnprocessedIdentityIds"`
}

func (i *Identity) deleteIdentities(ctx context.Context, in *deleteIdentitiesInput) (*deleteIdentitiesOutput, error) {
	out := &deleteIdentitiesOutput{UnprocessedIdentityIds: []unprocessedIdentity{}}
	for _, id := range in.IdentityIdsToDelete {
		sc, rec, _, err := i.findIdentity(ctx, id)
		if err != nil {
			out.UnprocessedIdentityIds = append(out.UnprocessedIdentityIds, unprocessedIdentity{id, "InternalServerError"})
			continue
		}
		if err := delObj(ctx, sc.db, rec.PoolId, "identity", id); err != nil {
			return nil, err
		}
		// Links from logins to the identity go with it.
		if _, err := sc.db.ExecContext(ctx, `DELETE FROM cognito_objects WHERE pool_id = ? AND kind = 'identity-login' AND data = ?`, rec.PoolId, `"`+id+`"`); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type identityTagInput struct {
	ResourceArn string            `json:"ResourceArn"`
	Tags        map[string]string `json:"Tags"`
	TagKeys     []string          `json:"TagKeys"`
}

func (i *Identity) poolByARN(ctx context.Context, arn string) (scope, *identityPool, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "cognito-identity" || !strings.HasPrefix(a.Resource, "identitypool/") {
		return scope{}, nil, invalidParam("%q isn't an identity pool ARN.", arn)
	}
	return i.callerPool(ctx, strings.TrimPrefix(a.Resource, "identitypool/"))
}

func (i *Identity) tagResource(ctx context.Context, in *identityTagInput) (*struct{}, error) {
	sc, p, err := i.poolByARN(ctx, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	if p.IdentityPoolTags == nil {
		p.IdentityPoolTags = map[string]string{}
	}
	for k, v := range in.Tags {
		p.IdentityPoolTags[k] = v
	}
	return &struct{}{}, putObj(ctx, sc.db, p.IdentityPoolId, "identity-pool", p.IdentityPoolId, p)
}

func (i *Identity) untagResource(ctx context.Context, in *identityTagInput) (*struct{}, error) {
	sc, p, err := i.poolByARN(ctx, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	for _, k := range in.TagKeys {
		delete(p.IdentityPoolTags, k)
	}
	return &struct{}{}, putObj(ctx, sc.db, p.IdentityPoolId, "identity-pool", p.IdentityPoolId, p)
}

func (i *Identity) listTagsForResource(ctx context.Context, in *identityTagInput) (*listTagsOutput, error) {
	_, p, err := i.poolByARN(ctx, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	tags := p.IdentityPoolTags
	if tags == nil {
		tags = map[string]string{}
	}
	return &listTagsOutput{tags}, nil
}
