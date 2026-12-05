package cognito

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// adminScope is the one scope tokens from the sign-in APIs carry.
const adminScopeName = "aws.cognito.signin.user.admin"

// protectedClaims can't be changed or removed by a PreTokenGeneration trigger.
var protectedClaims = []string{"sub", "iss", "aud", "exp", "iat", "auth_time", "jti", "origin_jti", "event_id",
	"token_use", "client_id", "scope", "version"}

type authResult struct {
	oauthScopes       sql.NullString
	NewDeviceMetadata *deviceMetadata `json:"NewDeviceMetadata,omitempty"`
	AccessToken       string          `json:"AccessToken,omitempty"`
	ExpiresIn         int             `json:"ExpiresIn,omitempty"`
	TokenType         string          `json:"TokenType,omitempty"`
	RefreshToken      string          `json:"RefreshToken,omitempty"`
	IdToken           string          `json:"IdToken,omitempty"`
}

// signIn is one sign-in's identity: who, with which client, how and when.
type signIn struct {
	reuseBrowserSession bool
	implicit            bool
	oauth               bool
	scopes, nonce       string
	sc                  scope
	p                   *poolRecord
	c                   *userPoolClient
	u                   *user
	source              string // the PreTokenGeneration trigger source
	authTime            time.Time
	origin              string // the refresh token family: origin_jti
	meta                map[string]string
}

// claimValue turns an attribute into the JSON type its schema gives it.
func (p *poolRecord) claimValue(name, value string) any {
	if sa := p.schemaFor(name); sa != nil {
		switch sa.AttributeDataType {
		case "Boolean":
			return value == "true"
		case "Number":
			if n, err := strconv.ParseFloat(value, 64); err == nil {
				return n
			}
		}
	}
	return value
}

// issue makes the ID and access tokens of a sign-in, applying the
// PreTokenGeneration trigger.
func (s *Service) issue(ctx context.Context, in *signIn) (idToken, accessToken string, err error) {
	p, c, u := in.p, in.c, in.u
	groups, err := s.groupsOf(ctx, in.sc, p.Pool.Id, u.Username)
	if err != nil {
		return "", "", err
	}
	now := s.now()
	iss := s.issuer(p.Pool.Id)
	common := func(use string) map[string]any {
		return map[string]any{"sub": u.sub(), "iss": iss, "origin_jti": in.origin, "event_id": s.uuid(), "token_use": use,
			"auth_time": in.authTime.Unix(), "iat": now.Unix(), "jti": s.uuid()}
	}
	id := common("id")
	id["cognito:username"] = u.Username
	id["aud"] = c.ClientId
	if len(u.Identities) > 0 {
		id["identities"] = u.Identities
	}
	id["exp"] = now.Add(c.idTTL()).Unix()
	for name, value := range u.Attrs {
		if name == "sub" || len(c.ReadAttributes) > 0 && !slices.Contains(c.ReadAttributes, name) {
			continue
		}
		id[name] = p.claimValue(name, value)
	}
	access := common("access")
	access["version"] = 2
	access["client_id"] = c.ClientId
	access["scope"] = adminScopeName
	if in.oauth {
		access["scope"] = in.scopes
		if in.nonce != "" {
			id["nonce"] = in.nonce
		}
	}
	access["username"] = u.Username
	access["exp"] = now.Add(c.accessTTL()).Unix()

	var names, roles []string
	preferred := ""
	for _, g := range groups {
		names = append(names, g.GroupName)
		if g.RoleArn != "" {
			roles = append(roles, g.RoleArn)
			if preferred == "" {
				preferred = g.RoleArn
			}
		}
	}
	setGroups := func(names, roles []string, preferred string) {
		for _, m := range []map[string]any{id, access} {
			delete(m, "cognito:groups")
		}
		delete(id, "cognito:roles")
		delete(id, "cognito:preferred_role")
		if len(names) > 0 {
			id["cognito:groups"], access["cognito:groups"] = names, names
		}
		if len(roles) > 0 {
			id["cognito:roles"] = roles
		}
		if preferred != "" {
			id["cognito:preferred_role"] = preferred
		}
	}
	setGroups(names, roles, preferred)

	if err := s.preTokenGeneration(ctx, in, id, access, names, roles, preferred, setGroups); err != nil {
		return "", "", err
	}
	if idToken, err = signJWT(p.key, p.KeyID, id); err != nil {
		return "", "", err
	}
	accessToken, err = signJWT(p.key, p.KeyID, access)
	return idToken, accessToken, err
}

// preTokenGeneration lets the trigger add, override and suppress claims
// (and, for version 2, scopes), and override the group claims.
func (s *Service) preTokenGeneration(ctx context.Context, in *signIn, id, access map[string]any, names, roles []string, preferred string, setGroups func([]string, []string, string)) error {
	p := in.p
	version := "1"
	if cfg := p.Pool.LambdaConfig; cfg != nil && cfg.PreTokenGenerationConfig != nil && cfg.PreTokenGenerationConfig.LambdaArn != "" {
		switch cfg.PreTokenGenerationConfig.LambdaVersion {
		case "V2_0":
			version = "2"
		case "V3_0":
			version = "3"
		}
	}
	req := object{"userAttributes": userAttrs(in.u), "clientMetadata": in.meta,
		"groupConfiguration": object{"groupsToOverride": nonNil(names), "iamRolesToOverride": nonNil(roles), "preferredRole": nullIfEmpty(preferred)}}
	if version != "1" {
		req["scopes"] = strings.Fields(strOf(access["scope"]))
	}
	ev := s.event(p, in.c.ClientId, in.source, in.u.Username, req)
	ev["version"] = version
	resp, called, err := s.trigger(ctx, p, "PreTokenGeneration", ev)
	if err != nil || !called {
		return err
	}
	apply := func(claims map[string]any, add object, suppress any) {
		for k, v := range add {
			if !slices.Contains(protectedClaims, k) {
				claims[k] = v
			}
		}
		if list, ok := suppress.([]any); ok {
			for _, k := range list {
				if name, ok := k.(string); ok && !slices.Contains(protectedClaims, name) {
					delete(claims, name)
				}
			}
		}
	}
	var groupOverride object
	if d, ok := resp["claimsOverrideDetails"].(object); ok {
		add, _ := d["claimsToAddOrOverride"].(object)
		apply(id, add, d["claimsToSuppress"])
		groupOverride, _ = d["groupOverrideDetails"].(object)
	}
	if d, ok := resp["claimsAndScopeOverrideDetails"].(object); ok {
		if t, ok := d["idTokenGeneration"].(object); ok {
			add, _ := t["claimsToAddOrOverride"].(object)
			apply(id, add, t["claimsToSuppress"])
		}
		if t, ok := d["accessTokenGeneration"].(object); ok {
			add, _ := t["claimsToAddOrOverride"].(object)
			apply(access, add, t["claimsToSuppress"])
			scopes := strings.Fields(strOf(access["scope"]))
			if list, ok := t["scopesToAdd"].([]any); ok {
				for _, v := range list {
					if name, ok := v.(string); ok && !slices.Contains(scopes, name) {
						scopes = append(scopes, name)
					}
				}
			}
			if list, ok := t["scopesToSuppress"].([]any); ok {
				for _, v := range list {
					scopes = slices.DeleteFunc(scopes, func(x string) bool { return x == v })
				}
			}
			access["scope"] = strings.Join(scopes, " ")
		}
		groupOverride, _ = d["groupOverrideDetails"].(object)
	}
	if groupOverride != nil {
		setGroups(stringList(groupOverride["groupsToOverride"]), stringList(groupOverride["iamRolesToOverride"]), strOf(groupOverride["preferredRole"]))
	}
	return nil
}

func nonNil(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func stringList(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// complete makes the sign-in's tokens, with a new refresh token, for a
// sign-in that has finished.
func (s *Service) complete(ctx context.Context, in *signIn) (*authResult, error) {
	in.origin = s.uuid()
	id, access, err := s.issue(ctx, in)
	if err != nil {
		return nil, err
	}
	refresh := s.token(120)
	_, err = in.sc.db.ExecContext(ctx, `INSERT INTO cognito_tokens (token, pool_id, client_id, username, origin_jti, auth_time, expires, oauth_scope) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		refresh, in.p.Pool.Id, in.c.ClientId, in.u.Username, in.origin, in.authTime.Unix(), s.now().Add(in.c.refreshTTL()).Unix(), oauthScope(in))
	if err != nil {
		return nil, err
	}
	if in.implicit {
		refresh = ""
	}
	return &authResult{AccessToken: access, IdToken: id, RefreshToken: refresh, TokenType: "Bearer", ExpiresIn: int(in.c.accessTTL() / time.Second)}, nil
}

// refreshRow is a stored refresh token.
func oauthScope(in *signIn) any {
	if in.oauth {
		return in.scopes
	}
	return nil
}

type refreshRow struct {
	oauthScope                     sql.NullString
	pool, client, username, origin string
	authTime, expires              int64
	revoked                        bool
}

func (s *Service) loadRefresh(ctx context.Context, sc scope, token string) (*refreshRow, error) {
	r := &refreshRow{}
	err := sc.db.QueryRowContext(ctx, `SELECT pool_id, client_id, username, origin_jti, auth_time, expires, revoked, oauth_scope FROM cognito_tokens WHERE token = ?`, token).
		Scan(&r.pool, &r.client, &r.username, &r.origin, &r.authTime, &r.expires, &r.revoked, &r.oauthScope)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// refresh answers REFRESH_TOKEN_AUTH: new ID and access tokens for a valid
// refresh token. It doesn't issue another refresh token.
func (s *Service) refresh(ctx context.Context, sc scope, p *poolRecord, c *userPoolClient, token, secretHash string, clientAuthenticated bool) (*authResult, error) {
	r, err := s.loadRefresh(ctx, sc, token)
	if err != nil {
		return nil, err
	}
	if r == nil || r.pool != p.Pool.Id || r.client != c.ClientId || s.now().Unix() >= r.expires {
		return nil, notAuthorized("Invalid Refresh Token")
	}
	if r.revoked {
		return nil, notAuthorized("Refresh Token has been revoked")
	}
	u, err := s.loadUserByKey(ctx, sc, p, p.ukey(r.username))
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, notAuthorized("Invalid Refresh Token")
	}
	if !clientAuthenticated && c.ClientSecret != "" && secretHash != secretHashOf(c, u.Username) && secretHash != secretHashOf(c, u.sub()) {
		return nil, notAuthorized("Unable to verify secret hash for client %s", c.ClientId)
	}
	if u.Disabled {
		return nil, notAuthorized("User is disabled.")
	}
	in := &signIn{sc: sc, p: p, c: c, u: u, source: "TokenGeneration_RefreshTokens", authTime: time.Unix(r.authTime, 0), origin: r.origin, oauth: r.oauthScope.Valid, scopes: r.oauthScope.String}
	id, access, err := s.issue(ctx, in)
	if err != nil {
		return nil, err
	}
	return &authResult{AccessToken: access, IdToken: id, TokenType: "Bearer", ExpiresIn: int(c.accessTTL() / time.Second), oauthScopes: r.oauthScope}, nil
}

// revokeUserTokens revokes every refresh token of a user, and with them the
// access tokens issued from those sign-ins.
func (s *Service) revokeUserTokens(ctx context.Context, sc scope, poolID, username string) error {
	_, err := sc.db.ExecContext(ctx, `UPDATE cognito_tokens SET revoked = 1 WHERE pool_id = ? AND username = ?`, poolID, username)
	return err
}

// callerToken is a verified access token and what it names.
type callerToken struct {
	sc     scope
	p      *poolRecord
	u      *user
	claims map[string]any
}

// authenticate checks an access token of the self-service APIs: signature,
// expiry, that it hasn't been revoked, and that its user still exists and is
// enabled.
func (s *Service) authenticate(ctx context.Context, token string) (*callerToken, error) {
	return s.authToken(ctx, token, true)
}

// authToken is authenticate; adminScope says whether the token must carry
// the scope the sign-in APIs give (the userInfo endpoint takes any).
func (s *Service) authToken(ctx context.Context, token string, adminScope bool) (*callerToken, error) {
	_, claims, _, _, err := parseJWT(token)
	if err != nil {
		return nil, notAuthorized("Invalid Access Token")
	}
	iss, _ := claims["iss"].(string)
	poolID := iss[strings.LastIndex(iss, "/")+1:]
	sc, p, err := s.findPool(ctx, poolID)
	if err != nil {
		return nil, notAuthorized("Invalid Access Token")
	}
	claims, err = verifyJWT(&p.key.PublicKey, p.KeyID, token)
	if err != nil {
		return nil, notAuthorized("Invalid Access Token")
	}
	if exp, _ := claimNumber(claims, "exp"); s.now().Unix() >= exp {
		return nil, notAuthorized("Access Token has expired")
	}
	if claims["token_use"] != "access" {
		return nil, notAuthorized("Invalid Access Token")
	}
	if scopes, _ := claims["scope"].(string); adminScope && !slices.Contains(strings.Fields(scopes), adminScopeName) {
		return nil, notAuthorized("Access Token does not have required scopes")
	}
	origin, _ := claims["origin_jti"].(string)
	var revoked bool
	err = sc.db.QueryRowContext(ctx, `SELECT revoked FROM cognito_tokens WHERE origin_jti = ? LIMIT 1`, origin).Scan(&revoked)
	if errors.Is(err, sql.ErrNoRows) || err == nil && revoked {
		return nil, notAuthorized("Access Token has been revoked")
	}
	if err != nil {
		return nil, err
	}
	name, _ := claims["username"].(string)
	u, err := s.loadUserByKey(ctx, sc, p, p.ukey(name))
	if err != nil {
		return nil, err
	}
	if u == nil || u.sub() != claims["sub"] {
		return nil, notAuthorized("Access Token has been revoked")
	}
	if u.Disabled {
		return nil, notAuthorized("User is disabled.")
	}
	return &callerToken{sc, p, u, claims}, nil
}
