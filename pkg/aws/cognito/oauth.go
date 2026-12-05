package cognito

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"
)

// The pool's HTTP endpoints, served on the edge under /<poolId>/: the JWKS
// and OpenID configuration documents, the OAuth token endpoint and userInfo.

// HTTPMatch reports whether a request path belongs to a user pool's HTTP
// endpoints: its first segment is a pool ID. No S3 bucket name can match,
// since bucket names have no underscores or capital letters.
func HTTPMatch(path string) bool {
	seg, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return isPoolID(seg)
}

// HTTPHandler serves the pool's HTTP endpoints.
func (s *Service) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		poolID, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		switch rest {
		case ".well-known/jwks.json":
			s.serveJWKS(w, r, poolID)
		case ".well-known/openid-configuration":
			s.serveOpenIDConfiguration(w, r, poolID)
		case "oauth2/token", "oauth2/revoke":
			s.serveToken(w, r, poolID, rest == "oauth2/revoke")
		case "oauth2/userInfo":
			s.serveUserInfo(w, r, poolID)
		case "login", "logout", "signup", "confirm", "confirmUser", "forgotPassword", "oauth2/authorize":
			s.hosted(w, r, poolID, rest)
		case "branding.css", "branding-image":
			s.serveBranding(w, r, poolID, rest)
		case "oauth2/idpresponse", "saml2/idpresponse":
			s.federationResponse(w, r, poolID, rest)
		case "import":
			s.uploadImport(w, r, poolID)
		default:
			http.NotFound(w, r)
		}
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	body := map[string]string{"error": code}
	if desc != "" {
		body["error_description"] = desc
	}
	writeJSON(w, status, body)
}

func (s *Service) serveJWKS(w http.ResponseWriter, r *http.Request, poolID string) {
	_, p, err := s.findPool(r.Context(), poolID)
	if err != nil {
		oauthError(w, http.StatusNotFound, "not_found", "There is no user pool "+poolID+".")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]string{jwk(&p.key.PublicKey, p.KeyID)}})
}

func (s *Service) serveOpenIDConfiguration(w http.ResponseWriter, r *http.Request, poolID string) {
	_, p, err := s.findPool(r.Context(), poolID)
	if err != nil {
		oauthError(w, http.StatusNotFound, "not_found", "There is no user pool "+poolID+".")
		return
	}
	iss := s.issuer(p.Pool.Id)
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": iss, "jwks_uri": iss + "/.well-known/jwks.json",
		"authorization_endpoint": iss + "/oauth2/authorize", "token_endpoint": iss + "/oauth2/token",
		"userinfo_endpoint":                     iss + "/oauth2/userInfo",
		"code_challenge_methods_supported":      []string{"S256", "plain"},
		"grant_types_supported":                 []string{"authorization_code", "implicit", "client_credentials", "refresh_token"},
		"response_types_supported":              []string{"code", "token"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"scopes_supported":                      []string{"openid", "email", "phone", "profile"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
		"claims_supported": []string{"sub", "iss", "auth_time", "iat", "jti", "cognito:username", "email", "email_verified",
			"phone_number", "phone_number_verified", "cognito:groups"},
	})
}

// serveToken is the OAuth token endpoint, for client_credentials and
// refresh_token.
func (s *Service) serveToken(w http.ResponseWriter, r *http.Request, poolID string, revoke bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "Use POST.")
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		oauthError(w, http.StatusBadRequest, "invalid_request", "The token request must be application/x-www-form-urlencoded.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "The request body isn't a valid form.")
		return
	}
	ctx := r.Context()
	clientID, secret, basic := r.BasicAuth()
	if !basic {
		clientID, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	sc, p, err := s.findPool(ctx, poolID)
	if err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client", "")
		return
	}
	c, err := getObj[userPoolClient](ctx, sc.db, p.Pool.Id, "client", clientID)
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	if c == nil || c.ClientSecret != "" && secret != c.ClientSecret {
		oauthError(w, http.StatusBadRequest, "invalid_client", "")
		return
	}
	if revoke {
		token := r.PostForm.Get("token")
		if token == "" {
			oauthError(w, 400, "invalid_request", "token is required.")
			return
		}
		if _, err := s.revokeToken(ctx, &revokeTokenInput{Token: token, ClientId: clientID, ClientSecret: secret}); err != nil {
			oauthError(w, 400, "unsupported_token_type", "")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}
	switch grant := r.PostForm.Get("grant_type"); grant {
	case "client_credentials":
		s.clientCredentials(w, r, sc, p, c, secret)
	case "refresh_token":
		res, err := s.refresh(ctx, sc, p, c, r.PostForm.Get("refresh_token"), "", true)
		if err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "")
			return
		}
		scopes := adminScopeName + " openid"
		if res.oauthScopes.Valid {
			scopes = res.oauthScopes.String
		}
		writeJSON(w, http.StatusOK, oauthTokens(res, scopes))
	case "authorization_code":
		s.exchangeCode(w, r, sc, p, c)
	case "":
		oauthError(w, http.StatusBadRequest, "invalid_request", "grant_type is required.")
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "")
	}
}

func (s *Service) clientCredentials(w http.ResponseWriter, r *http.Request, sc scope, p *poolRecord, c *userPoolClient, secret string) {
	if c.ClientSecret == "" {
		oauthError(w, http.StatusBadRequest, "invalid_client", "The client has no secret, which client_credentials needs.")
		return
	}
	if !c.AllowedOAuthFlowsUserPoolClient || !slices.Contains(c.AllowedOAuthFlows, "client_credentials") {
		oauthError(w, http.StatusBadRequest, "unauthorized_client", "")
		return
	}
	custom, err := s.customScopes(r.Context(), sc, p.Pool.Id)
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	scopes := strings.Fields(r.PostForm.Get("scope"))
	if len(scopes) == 0 {
		for _, sc := range c.AllowedOAuthScopes {
			if custom[sc] {
				scopes = append(scopes, sc)
			}
		}
	}
	for _, sco := range scopes {
		if !custom[sco] || !slices.Contains(c.AllowedOAuthScopes, sco) {
			oauthError(w, http.StatusBadRequest, "invalid_scope", "")
			return
		}
	}
	if len(scopes) == 0 {
		oauthError(w, http.StatusBadRequest, "invalid_scope", "The client has no custom scopes to grant.")
		return
	}
	now := s.now()
	claims := map[string]any{"sub": c.ClientId, "token_use": "access", "scope": strings.Join(scopes, " "),
		"auth_time": now.Unix(), "iss": s.issuer(p.Pool.Id), "exp": now.Add(c.accessTTL()).Unix(), "iat": now.Unix(),
		"version": 2, "jti": s.uuid(), "client_id": c.ClientId}
	token, err := signJWT(p.key, p.KeyID, claims)
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"access_token": token, "expires_in": int(c.accessTTL() / time.Second), "token_type": "Bearer"})
}

func (s *Service) serveUserInfo(w http.ResponseWriter, r *http.Request, poolID string) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		oauthError(w, http.StatusUnauthorized, "invalid_token", "Send the access token as Authorization: Bearer <token>.")
		return
	}
	t, err := s.authToken(r.Context(), token, false)
	if err != nil || t.p.Pool.Id != poolID {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		oauthError(w, http.StatusUnauthorized, "invalid_token", "")
		return
	}
	scope, _ := t.claims["scope"].(string)
	scopes := strings.Fields(scope)
	sdkOnly := scope == adminScopeName
	if !sdkOnly && !slices.Contains(scopes, "openid") {
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
		oauthError(w, 403, "insufficient_scope", "The access token needs the openid scope.")
		return
	}
	cid, _ := t.claims["client_id"].(string)
	c, err := getObj[userPoolClient](r.Context(), t.sc.db, poolID, "client", cid)
	if err != nil || c == nil {
		oauthError(w, 401, "invalid_token", "")
		return
	}
	out := map[string]any{"sub": t.u.sub(), "username": t.u.Username}
	for name, value := range t.u.Attrs {
		if name == "sub" || len(c.ReadAttributes) > 0 && !slices.Contains(c.ReadAttributes, name) {
			continue
		}
		if !sdkOnly {
			switch name {
			case "email", "email_verified":
				if !slices.Contains(scopes, "email") && !slices.Contains(scopes, "profile") {
					continue
				}
			case "phone_number", "phone_number_verified":
				if !slices.Contains(scopes, "phone") && !slices.Contains(scopes, "profile") {
					continue
				}
			default:
				if !slices.Contains(scopes, "profile") {
					continue
				}
			}
		}
		out[name] = t.p.claimValue(name, value)
	}
	writeJSON(w, http.StatusOK, out)
}
