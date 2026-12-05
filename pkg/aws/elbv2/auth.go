package elbv2

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type Cognito interface {
	LoadBalancerClient(context.Context, string, string, string, string, string) (string, string, error)
}

type authConfig struct {
	issuer, authorize, token, userInfo, client, secret string
	cookie, scope, unauthenticated                     string
	extra                                              fields
	ttl                                                time.Duration
}

type authFlow struct {
	config                                        authConfig
	listener, action, callback, returnPath, nonce string
	expires                                       time.Time
}

type authSession struct {
	listener, action, subject, access, claims string
	expires                                   time.Time
}

func authSettings(a fields) fields {
	if a.str("Type") == "authenticate-cognito" {
		return a.obj("AuthenticateCognitoConfig")
	}
	return a.obj("AuthenticateOidcConfig")
}

func validateAuth(a fields) error {
	d := authSettings(a)
	var required []string
	if a.str("Type") == "authenticate-cognito" {
		required = []string{"UserPoolArn", "UserPoolClientId", "UserPoolDomain"}
	} else {
		required = []string{"Issuer", "AuthorizationEndpoint", "TokenEndpoint", "UserInfoEndpoint", "ClientId"}
		for _, key := range required[:4] {
			u, err := url.Parse(d.str(key))
			if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" {
				return invalid("Invalid %s URL", key)
			}
		}
		if d.str("ClientSecret") == "" {
			return invalid("ClientSecret is required")
		}
	}
	for _, key := range required {
		if d.str(key) == "" {
			return invalid("%s is required", key)
		}
	}
	if v := d.str("OnUnauthenticatedRequest"); v != "" && v != "authenticate" && v != "allow" && v != "deny" {
		return invalid("Invalid OnUnauthenticatedRequest value")
	}
	if name := d.str("SessionCookieName"); name != "" {
		if err := (&http.Cookie{Name: name, Value: "x"}).Valid(); err != nil {
			return invalid("Invalid session cookie name")
		}
	}
	d.defaults(fields{"SessionCookieName": "AWSELBAuthSessionCookie", "Scope": "openid", "SessionTimeout": float64(604800), "OnUnauthenticatedRequest": "authenticate"})
	if n := d.num("SessionTimeout"); n < 1 || n > 604800 {
		return invalid("SessionTimeout must be between 1 and 604800 seconds")
	}
	return nil
}

func (s *Service) authConfig(ctx context.Context, l *socket, a fields) (authConfig, error) {
	d := authSettings(a)
	c := authConfig{
		cookie: d.str("SessionCookieName"), scope: d.str("Scope"), unauthenticated: d.str("OnUnauthenticatedRequest"),
		ttl: duration(d.num("SessionTimeout")), extra: d.obj("AuthenticationRequestExtraParams"),
	}
	if a.str("Type") == "authenticate-cognito" {
		if s.opts.Cognito == nil {
			return c, errors.New("Cognito is disabled")
		}
		base, secret, err := s.opts.Cognito.LoadBalancerClient(ctx, l.account, l.region, d.str("UserPoolArn"), d.str("UserPoolClientId"), d.str("UserPoolDomain"))
		if err != nil {
			return c, err
		}
		c.issuer, c.client, c.secret = base, d.str("UserPoolClientId"), secret
		c.authorize, c.token, c.userInfo = base+"/oauth2/authorize", base+"/oauth2/token", base+"/oauth2/userInfo"
	} else {
		c.issuer, c.client, c.secret = d.str("Issuer"), d.str("ClientId"), d.str("ClientSecret")
		c.authorize, c.token, c.userInfo = d.str("AuthorizationEndpoint"), d.str("TokenEndpoint"), d.str("UserInfoEndpoint")
	}
	return c, nil
}

func (s *Service) authenticate(l *socket, w http.ResponseWriter, r *http.Request, a fields) bool {
	d := authSettings(a)
	raw, _ := json.Marshal(a)
	action := s.sign(string(raw))
	if c, err := r.Cookie(d.str("SessionCookieName")); err == nil {
		s.mu.Lock()
		session := s.authSessions[c.Value]
		s.mu.Unlock()
		if session.listener == l.arn && session.action == action && s.now().Before(session.expires) {
			r.Header.Set("X-Amzn-Oidc-Identity", session.subject)
			r.Header.Set("X-Amzn-Oidc-Accesstoken", session.access)
			r.Header.Set("X-Amzn-Oidc-Data", session.claims)
			return true
		}
	}
	switch d.str("OnUnauthenticatedRequest") {
	case "allow":
		return true
	case "deny":
		http.Error(w, "Unauthorized", 401)
		return false
	}
	config, err := s.authConfig(r.Context(), l, a)
	if err != nil {
		http.Error(w, "Authentication service unavailable", 502)
		return false
	}
	u, err := url.Parse(config.authorize)
	if err != nil {
		http.Error(w, "Invalid authorization endpoint", 500)
		return false
	}
	// A listener can use a .localhost name or a loopback address. Only construct
	// a callback on a locally reachable host.
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	ip := net.ParseIP(host)
	if host != "localhost" && !strings.HasSuffix(host, ".localhost") && (ip == nil || !ip.IsLoopback()) {
		http.Error(w, "Use a localhost listener URL for authentication", 400)
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	callback := (&url.URL{Scheme: scheme, Host: r.Host, Path: "/oauth2/idpresponse"}).String()
	state, nonce := id(), id()
	returnPath := r.URL.RequestURI()
	if !strings.HasPrefix(returnPath, "/") || strings.HasPrefix(returnPath, "//") || strings.Contains(returnPath, "\\") {
		returnPath = "/"
	}
	s.mu.Lock()
	if s.listeners[l.arn] != l {
		s.mu.Unlock()
		http.Error(w, "Service Unavailable", 503)
		return false
	}
	s.authFlows[state] = authFlow{config, l.arn, action, callback, returnPath, nonce, s.now().Add(5 * time.Minute)}
	s.mu.Unlock()
	query := u.Query()
	for k := range config.extra {
		query.Set(k, config.extra.str(k))
	}
	query.Set("client_id", config.client)
	query.Set("redirect_uri", callback)
	query.Set("scope", config.scope)
	query.Set("response_type", "code")
	query.Set("state", state)
	u.RawQuery = query.Encode()
	http.SetCookie(w, &http.Cookie{Name: "AWSALBAuthNonce", Value: nonce, Path: "/", MaxAge: 300, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u.String(), 302)
	return false
}

func (s *Service) authCallback(l *socket, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	state, code := q.Get("state"), q.Get("code")
	cookie, err := r.Cookie("AWSALBAuthNonce")
	s.mu.Lock()
	flow, ok := s.authFlows[state]
	ok = ok && err == nil && cookie.Value == flow.nonce && flow.listener == l.arn && s.now().Before(flow.expires)
	if ok {
		delete(s.authFlows, state)
	}
	s.mu.Unlock()
	if !ok || code == "" || r.Method != http.MethodGet {
		http.Error(w, "Invalid authentication callback", 401)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	tokens, claims, err := exchange(ctx, flow, code)
	if err != nil {
		http.Error(w, "Authentication exchange failed", 502)
		return
	}
	expires := s.now().Add(flow.config.ttl)
	if tokens.ExpiresIn > 0 {
		if tokenExpiry := s.now().Add(duration(tokens.ExpiresIn)); tokenExpiry.Before(expires) {
			expires = tokenExpiry
		}
	}
	subject := claims.str("sub")
	jwt, err := s.signClaims(l, flow.config, claims, expires)
	if err != nil {
		http.Error(w, "Authentication exchange failed", 502)
		return
	}
	sessionID := id()
	s.mu.Lock()
	if s.listeners[l.arn] != l {
		s.mu.Unlock()
		http.Error(w, "Service Unavailable", 503)
		return
	}
	s.authSessions[sessionID] = authSession{l.arn, flow.action, subject, tokens.AccessToken, jwt, expires}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: flow.config.cookie, Value: sessionID, Path: "/", MaxAge: int(expires.Sub(s.now()) / time.Second), HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
	http.SetCookie(w, &http.Cookie{Name: "AWSALBAuthNonce", Path: "/", MaxAge: -1, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, flow.returnPath, 302)
}

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

func exchange(ctx context.Context, flow authFlow, code string) (tokenResponse, fields, error) {
	c := flow.config
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {c.client}, "redirect_uri": {flow.callback}, "code": {code}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.token, strings.NewReader(form.Encode()))
	var tokens tokenResponse
	if err != nil {
		return tokens, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c.secret != "" {
		req.SetBasicAuth(c.client, c.secret)
	}
	if err := readAuthJSON(req, &tokens); err != nil {
		return tokens, nil, err
	}
	if tokens.AccessToken == "" {
		return tokens, nil, errors.New("missing access token")
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, c.userInfo, nil)
	if err != nil {
		return tokens, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tokens.AccessToken)
	var claims fields
	if err := readAuthJSON(req, &claims); err != nil {
		return tokens, nil, err
	}
	if claims.str("sub") == "" {
		return tokens, nil, errors.New("missing user subject")
	}
	return tokens, claims, nil
}

func readAuthJSON(req *http.Request, dst any) error {
	res, err := backendClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("identity provider returned HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(dst)
}

func jsonSegment(data fields) (string, error) {
	raw, err := json.Marshal(data)
	return base64.RawURLEncoding.EncodeToString(raw), err
}

func (s *Service) signClaims(l *socket, c authConfig, claims fields, expires time.Time) (string, error) {
	header, err := jsonSegment(fields{"alg": "ES256", "kid": s.keyID, "signer": l.balancer, "iss": c.issuer, "client": c.client, "exp": expires.Unix()})
	if err != nil {
		return "", err
	}
	body, err := jsonSegment(claims)
	if err != nil {
		return "", err
	}
	data := header + "." + body
	hash := sha256.Sum256([]byte(data))
	x, y, err := ecdsa.Sign(rand.Reader, s.claimKey, hash[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	x.FillBytes(sig[:32])
	y.FillBytes(sig[32:])
	return data + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// publicActions keeps write-only OIDC client secrets out of query and console responses.
func publicActions(actions []any) []any {
	if !slices.ContainsFunc(records(actions), func(a fields) bool { return a.str("Type") == "authenticate-oidc" }) {
		return actions
	}
	result := make([]any, 0, len(actions))
	for _, a := range records(actions) {
		if a.str("Type") == "authenticate-oidc" {
			a = maps.Clone(a)
			config := maps.Clone(authSettings(a))
			delete(config, "ClientSecret")
			delete(config, "UseExistingClientSecret")
			a["AuthenticateOidcConfig"] = config
		}
		result = append(result, a)
	}
	return result
}

func keepOIDCSecret(old, new []any) {
	for _, a := range records(new) {
		if a.str("Type") != "authenticate-oidc" {
			continue
		}
		config := authSettings(a)
		if !config.flag("UseExistingClientSecret") || config.str("ClientSecret") != "" {
			continue
		}
		for _, existing := range records(old) {
			if existing.str("Type") == "authenticate-oidc" {
				config["ClientSecret"] = authSettings(existing).str("ClientSecret")
				break
			}
		}
		delete(config, "UseExistingClientSecret")
	}
}

const AuthKeysPath = "/_aws-local/elb/auth-keys/"

func (s *Service) AuthKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != AuthKeysPath+s.keyID {
		http.NotFound(w, r)
		return
	}
	key, err := x509.MarshalPKIXPublicKey(&s.claimKey.PublicKey)
	if err != nil {
		http.Error(w, "Unable to encode the public key", 500)
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	pem.Encode(w, &pem.Block{Type: "PUBLIC KEY", Bytes: key})
}
