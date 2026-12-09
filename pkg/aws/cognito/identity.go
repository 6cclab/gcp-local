package cognito

import (
	"context"
	"crypto/rsa"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// IdentityTargetPrefix is the X-Amz-Target prefix of the identity pool API.
const IdentityTargetPrefix = "AWSCognitoIdentityService"

// RoleCredentials issues temporary credentials for an IAM role: aws-local's
// STS.
type RoleCredentials interface {
	IssueRoleCredentials(ctx context.Context, roleARN, sessionName string, d time.Duration) (accessKey, secretKey, sessionToken string, expires time.Time, err error)
}

// Identity is the identity pool API. It keeps its state with the user pools'.
type Identity struct {
	idp   *Service
	creds RoleCredentials
	table *protocol.Table
}

// NewIdentity returns the identity pool API over a user pool service's state.
// Logins from the service's pools are verified against their keys, and
// credentials come from creds.
func NewIdentity(idp *Service, creds RoleCredentials) *Identity {
	i := &Identity{idp: idp, creds: creds, table: protocol.NewTable("cognito-identity")}
	protocol.Register(i.table, "CreateIdentityPool", i.createIdentityPool)
	protocol.Register(i.table, "DescribeIdentityPool", i.describeIdentityPool)
	protocol.Register(i.table, "UpdateIdentityPool", i.updateIdentityPool)
	protocol.Register(i.table, "DeleteIdentityPool", i.deleteIdentityPool)
	protocol.Register(i.table, "ListIdentityPools", i.listIdentityPools)
	protocol.Register(i.table, "GetId", i.getID)
	protocol.Register(i.table, "GetOpenIdToken", i.getOpenIDToken)
	protocol.Register(i.table, "GetCredentialsForIdentity", i.getCredentialsForIdentity)
	protocol.Register(i.table, "SetIdentityPoolRoles", i.setIdentityPoolRoles)
	protocol.Register(i.table, "GetIdentityPoolRoles", i.getIdentityPoolRoles)
	protocol.Register(i.table, "ListIdentities", i.listIdentities)
	protocol.Register(i.table, "DescribeIdentity", i.describeIdentity)
	protocol.Register(i.table, "DeleteIdentities", i.deleteIdentities)
	protocol.Register(i.table, "TagResource", i.tagResource)
	protocol.Register(i.table, "UntagResource", i.untagResource)
	protocol.Register(i.table, "ListTagsForResource", i.listTagsForResource)
	return i
}

// Table is the identity pool operations.
func (i *Identity) Table() *protocol.Table { return i.table }

// Handler serves the identity pool API over awsJson 1.1.
func (i *Identity) Handler() http.Handler {
	return protocol.JSONHandler(i.table, IdentityTargetPrefix, "1.1")
}

type cognitoProvider struct {
	ProviderName         string `json:"ProviderName,omitempty"`
	ClientId             string `json:"ClientId,omitempty"`
	ServerSideTokenCheck bool   `json:"ServerSideTokenCheck,omitempty"`
}

// identityPool is an identity pool, as the API takes and returns it.
type identityPool struct {
	IdentityPoolId                 string            `json:"IdentityPoolId"`
	IdentityPoolName               string            `json:"IdentityPoolName"`
	AllowUnauthenticatedIdentities bool              `json:"AllowUnauthenticatedIdentities"`
	AllowClassicFlow               bool              `json:"AllowClassicFlow,omitempty"`
	SupportedLoginProviders        map[string]string `json:"SupportedLoginProviders,omitempty"`
	DeveloperProviderName          string            `json:"DeveloperProviderName,omitempty"`
	OpenIdConnectProviderARNs      []string          `json:"OpenIdConnectProviderARNs,omitempty"`
	CognitoIdentityProviders       []cognitoProvider `json:"CognitoIdentityProviders,omitempty"`
	SamlProviderARNs               []string          `json:"SamlProviderARNs,omitempty"`
	IdentityPoolTags               map[string]string `json:"IdentityPoolTags,omitempty"`
}

type identityRecord struct {
	IdentityId string        `json:"IdentityId"`
	PoolId     string        `json:"poolId"`
	Logins     []string      `json:"Logins"`
	Created    protocol.Time `json:"CreationDate"`
	Modified   protocol.Time `json:"LastModifiedDate"`
}

func identityARN(account string, p *identityPool) string {
	region, _, _ := strings.Cut(p.IdentityPoolId, ":")
	return awslocal.MakeARN("cognito-identity", region, account, "identitypool/"+p.IdentityPoolId)
}

func (i *Identity) newIdentityID(region string) string { return region + ":" + i.idp.uuid() }

// scopes lists the accounts to look in, the hint first.
func (i *Identity) scopes(ctx context.Context, hint string) []string {
	out := i.idp.accounts(ctx)
	if awslocal.ValidAccount(hint) {
		out = append([]string{hint}, slices.DeleteFunc(out, func(a string) bool { return a == hint })...)
	}
	return out
}

// findPool finds an identity pool by ID in any account.
func (i *Identity) findPool(ctx context.Context, id, accountHint string) (scope, *identityPool, error) {
	for _, account := range i.scopes(ctx, accountHint) {
		sc, err := i.idp.scopeFor(account)
		if err != nil {
			return sc, nil, err
		}
		p, err := getObj[identityPool](ctx, sc.db, id, "identity-pool", id)
		if err != nil {
			return sc, nil, err
		}
		if p != nil {
			return sc, p, nil
		}
	}
	return scope{}, nil, notFound("IdentityPool '%s' not found", id)
}

// callerPool finds an identity pool in the caller's account.
func (i *Identity) callerPool(ctx context.Context, id string) (scope, *identityPool, error) {
	sc, err := i.idp.scopeFor(callerAccount(ctx))
	if err != nil {
		return sc, nil, err
	}
	p, err := getObj[identityPool](ctx, sc.db, id, "identity-pool", id)
	if err == nil && p == nil {
		err = notFound("IdentityPool '%s' not found", id)
	}
	return sc, p, err
}

func (i *Identity) validatePool(p *identityPool) error {
	if p.IdentityPoolName == "" || len(p.IdentityPoolName) > 128 {
		return invalidParam("1 validation error detected: Value '%s' at 'identityPoolName' failed to satisfy constraint: Member must have length between 1 and 128", p.IdentityPoolName)
	}
	return nil
}

func (i *Identity) createIdentityPool(ctx context.Context, in *identityPool) (*identityPool, error) {
	if err := i.validatePool(in); err != nil {
		return nil, err
	}
	caller := protocol.CallerFrom(ctx)
	sc, err := i.idp.scopeFor(caller.Account)
	if err != nil {
		return nil, err
	}
	in.IdentityPoolId = i.newIdentityID(caller.Region)
	return in, putObj(ctx, sc.db, in.IdentityPoolId, "identity-pool", in.IdentityPoolId, in)
}

type identityPoolIDInput struct {
	IdentityPoolId string `json:"IdentityPoolId"`
}

func (i *Identity) describeIdentityPool(ctx context.Context, in *identityPoolIDInput) (*identityPool, error) {
	_, p, err := i.callerPool(ctx, in.IdentityPoolId)
	return p, err
}

func (i *Identity) updateIdentityPool(ctx context.Context, in *identityPool) (*identityPool, error) {
	sc, old, err := i.callerPool(ctx, in.IdentityPoolId)
	if err != nil {
		return nil, err
	}
	if err := i.validatePool(in); err != nil {
		return nil, err
	}
	if in.IdentityPoolTags == nil {
		in.IdentityPoolTags = old.IdentityPoolTags
	}
	return in, putObj(ctx, sc.db, in.IdentityPoolId, "identity-pool", in.IdentityPoolId, in)
}

func (i *Identity) deleteIdentityPool(ctx context.Context, in *identityPoolIDInput) (*struct{}, error) {
	sc, p, err := i.callerPool(ctx, in.IdentityPoolId)
	if err != nil {
		return nil, err
	}
	_, err = sc.db.ExecContext(ctx, `DELETE FROM cognito_objects WHERE pool_id = ?`, p.IdentityPoolId)
	return &struct{}{}, err
}

type listIdentityPoolsInput struct {
	MaxResults int    `json:"MaxResults"`
	NextToken  string `json:"NextToken"`
}

type identityPoolShort struct {
	IdentityPoolId   string `json:"IdentityPoolId"`
	IdentityPoolName string `json:"IdentityPoolName"`
}

type listIdentityPoolsOutput struct {
	IdentityPools []identityPoolShort `json:"IdentityPools"`
	NextToken     string              `json:"NextToken,omitempty"`
}

func (i *Identity) listIdentityPools(ctx context.Context, in *listIdentityPoolsInput) (*listIdentityPoolsOutput, error) {
	if in.MaxResults < 1 || in.MaxResults > 60 {
		return nil, invalidParam("1 validation error detected: Value '%d' at 'maxResults' failed to satisfy constraint: Member must have value between 1 and 60", in.MaxResults)
	}
	caller := protocol.CallerFrom(ctx)
	sc, err := i.idp.scopeFor(caller.Account)
	if err != nil {
		return nil, err
	}
	all, err := listObjs[identityPool](ctx, sc.db, "", "identity-pool")
	if err != nil {
		return nil, err
	}
	var out []identityPoolShort
	for _, p := range all {
		if strings.HasPrefix(p.IdentityPoolId, caller.Region+":") {
			out = append(out, identityPoolShort{p.IdentityPoolId, p.IdentityPoolName})
		}
	}
	page, next, err := paginate(out, in.MaxResults, in.NextToken)
	return &listIdentityPoolsOutput{page, next}, err
}

// Logins.

const idpProviderPrefix = "cognito-idp."

// loginSubject checks one login a caller presents and returns the subject it
// names. Only Cognito user pool tokens can be checked: that pool's key
// signs them.
func (i *Identity) loginSubject(ctx context.Context, p *identityPool, provider, token string) (sub, clientID string, claims map[string]any, err error) {
	rest, ok := strings.CutPrefix(provider, idpProviderPrefix)
	_, poolID, found := strings.Cut(rest, "/")
	if !ok || !found || !isPoolID(poolID) {
		return "", "", nil, notAuthorized("Invalid login token. aws-local checks Cognito user pool logins only.")
	}
	_, up, err := i.idp.findPool(ctx, poolID)
	if err != nil {
		return "", "", nil, notAuthorized("Invalid login token. Couldn't find the user pool %s.", poolID)
	}
	claims, err = i.idp.verify(up, token)
	if err != nil {
		return "", "", nil, notAuthorized("Invalid login token. %s", capitalize(err.Error()))
	}
	if claims["token_use"] != "id" {
		return "", "", nil, notAuthorized("Invalid login token. Token must be an ID token.")
	}
	clientID, _ = claims["aud"].(string)
	if !slices.ContainsFunc(p.CognitoIdentityProviders, func(c cognitoProvider) bool {
		return c.ProviderName == provider && c.ClientId == clientID
	}) {
		return "", "", nil, notAuthorized("Invalid login token. Issuer doesn't match providerName")
	}
	sub, _ = claims["sub"].(string)
	return sub, clientID, claims, nil
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

type getIDInput struct {
	AccountId      string            `json:"AccountId"`
	IdentityPoolId string            `json:"IdentityPoolId"`
	Logins         map[string]string `json:"Logins"`
}

type getIDOutput struct {
	IdentityId string `json:"IdentityId"`
}

func (i *Identity) getID(ctx context.Context, in *getIDInput) (*getIDOutput, error) {
	sc, p, err := i.findPool(ctx, in.IdentityPoolId, in.AccountId)
	if err != nil {
		return nil, err
	}
	if len(in.Logins) == 0 {
		if !p.AllowUnauthenticatedIdentities {
			return nil, notAuthorized("Unauthenticated access is not supported for this identity pool.")
		}
		rec, err := i.newIdentity(ctx, sc, p, nil)
		if err != nil {
			return nil, err
		}
		return &getIDOutput{rec.IdentityId}, nil
	}
	providers := sortedKeys(in.Logins)
	var keys []string
	for _, provider := range providers {
		sub, _, _, err := i.loginSubject(ctx, p, provider, in.Logins[provider])
		if err != nil {
			return nil, err
		}
		keys = append(keys, provider+"|"+sub)
	}
	for _, k := range keys {
		link, err := getObj[string](ctx, sc.db, p.IdentityPoolId, "identity-login", k)
		if err != nil {
			return nil, err
		}
		if link != nil {
			return &getIDOutput{*link}, nil
		}
	}
	rec, err := i.newIdentity(ctx, sc, p, providers)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		if err := putObj(ctx, sc.db, p.IdentityPoolId, "identity-login", k, rec.IdentityId); err != nil {
			return nil, err
		}
	}
	return &getIDOutput{rec.IdentityId}, nil
}

func (i *Identity) newIdentity(ctx context.Context, sc scope, p *identityPool, logins []string) (*identityRecord, error) {
	region, _, _ := strings.Cut(p.IdentityPoolId, ":")
	now := protocol.At(i.idp.now())
	rec := &identityRecord{IdentityId: i.newIdentityID(region), PoolId: p.IdentityPoolId, Logins: logins, Created: now, Modified: now}
	return rec, putObj(ctx, sc.db, p.IdentityPoolId, "identity", rec.IdentityId, rec)
}

// findIdentity finds an identity by ID in any account, with its pool.
func (i *Identity) findIdentity(ctx context.Context, id string) (scope, *identityRecord, *identityPool, error) {
	for _, account := range i.scopes(ctx, "") {
		sc, err := i.idp.scopeFor(account)
		if err != nil {
			return sc, nil, nil, err
		}
		rec, poolID, err := findObj[identityRecord](ctx, sc.db, "identity", id)
		if err != nil {
			return sc, nil, nil, err
		}
		if rec == nil {
			continue
		}
		p, err := getObj[identityPool](ctx, sc.db, poolID, "identity-pool", poolID)
		if err != nil || p == nil {
			return sc, nil, nil, notFound("IdentityPool '%s' not found", poolID)
		}
		return sc, rec, p, nil
	}
	return scope{}, nil, nil, notFound("Identity '%s' not found.", id)
}

// OpenID tokens.

type openIDTokenInput struct {
	IdentityId string            `json:"IdentityId"`
	Logins     map[string]string `json:"Logins"`
}

type openIDTokenOutput struct {
	IdentityId string `json:"IdentityId"`
	Token      string `json:"Token"`
}

func (i *Identity) getOpenIDToken(ctx context.Context, in *openIDTokenInput) (*openIDTokenOutput, error) {
	sc, rec, p, err := i.findIdentity(ctx, in.IdentityId)
	if err != nil {
		return nil, err
	}
	amr := []string{"unauthenticated"}
	if len(in.Logins) > 0 {
		amr = []string{"authenticated"}
		for _, provider := range sortedKeys(in.Logins) {
			if _, _, _, err := i.loginSubject(ctx, p, provider, in.Logins[provider]); err != nil {
				return nil, err
			}
			amr = append(amr, provider)
		}
	}
	key, kid, err := i.signingKey(ctx, sc)
	if err != nil {
		return nil, err
	}
	now := i.idp.now()
	token, err := signJWT(key, kid, map[string]any{"iss": "cognito-identity.amazonaws.com", "aud": p.IdentityPoolId,
		"sub": rec.IdentityId, "amr": amr, "iat": now.Unix(), "exp": now.Add(15 * time.Minute).Unix(), "auth_time": now.Unix()})
	return &openIDTokenOutput{rec.IdentityId, token}, err
}

type identityKey struct {
	KID string `json:"kid"`
	DER []byte `json:"key"`
}

// signingKey is the account's key for OpenID tokens, made on first use.
func (i *Identity) signingKey(ctx context.Context, sc scope) (*rsa.PrivateKey, string, error) {
	k, err := getObj[identityKey](ctx, sc.db, "identity", "key", "default")
	if err != nil {
		return nil, "", err
	}
	if k != nil {
		key, err := parseKey(k.DER)
		return key, k.KID, err
	}
	key, kid, err := i.idp.newSigningKey()
	if err != nil {
		return nil, "", err
	}
	der, err := marshalKey(key)
	if err != nil {
		return nil, "", err
	}
	return key, kid, putObj(ctx, sc.db, "identity", "key", "default", &identityKey{kid, der})
}
