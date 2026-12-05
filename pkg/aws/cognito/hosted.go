package cognito

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type authorization struct {
	Client, Redirect, Response, Scopes, State, Challenge, Method string
	Nonce, Provider                                              string
}

type authorizationCode struct {
	Request           authorization
	Username, Subject string
	AuthTime          int64
	Expires           int64
}

func parseAuthorization(c *userPoolClient, q url.Values) (authorization, string) {
	a := authorization{Client: c.ClientId, Redirect: q.Get("redirect_uri"), Response: q.Get("response_type"),
		Scopes: strings.Join(strings.Fields(q.Get("scope")), " "), State: q.Get("state"),
		Challenge: q.Get("code_challenge"), Method: q.Get("code_challenge_method"), Nonce: q.Get("nonce"), Provider: q.Get("identity_provider")}
	for _, key := range []string{"client_id", "redirect_uri", "response_type", "scope", "state", "code_challenge", "code_challenge_method", "nonce", "identity_provider"} {
		if len(q[key]) > 1 {
			return a, "invalid_request"
		}
	}
	u, err := url.Parse(a.Redirect)
	if err != nil || !validCallback(u) || !slices.Contains(c.CallbackURLs, a.Redirect) {
		return a, "invalid_request"
	}
	flow := a.Response
	if flow == "token" {
		flow = "implicit"
	}
	if flow != "code" && flow != "implicit" {
		return a, "unsupported_response_type"
	}
	if !c.AllowedOAuthFlowsUserPoolClient || !slices.Contains(c.AllowedOAuthFlows, flow) {
		return a, "unauthorized_client"
	}
	if a.Scopes == "" {
		a.Scopes = strings.Join(c.AllowedOAuthScopes, " ")
	}
	for _, scope := range strings.Fields(a.Scopes) {
		if !slices.Contains(c.AllowedOAuthScopes, scope) {
			return a, "invalid_scope"
		}
	}
	if a.Method == "" && a.Challenge != "" {
		a.Method = "plain"
	}
	if a.Method != "" && (flow != "code" || !validVerifier(a.Challenge) ||
		a.Method != "plain" && (a.Method != "S256" || len(a.Challenge) != 43)) {
		return a, "invalid_request"
	}
	if len(a.State) > 2048 || strings.ContainsAny(a.State, "\r\n\x00") {
		return a, "invalid_request"
	}
	return a, ""
}

func validCallback(u *url.URL) bool {
	if u == nil || u.Fragment != "" || u.User != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "", "javascript", "data", "file", "vbscript", "blob":
		return false
	case "http", "https":
		return u.Hostname() != ""
	default:
		return true
	}
}

func validVerifier(v string) bool {
	return len(v) >= 43 && len(v) <= 128 && strings.Trim(v, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~") == ""
}

func (s *Service) exchangeCode(w http.ResponseWriter, r *http.Request, sc scope, p *poolRecord, c *userPoolClient) {
	ctx, key := r.Context(), r.PostForm.Get("code")
	s.mu.Lock()
	code, err := getObj[authorizationCode](ctx, sc.db, p.Pool.Id, "oauth-code", key)
	if err == nil && code != nil {
		a := code.Request
		verifier := r.PostForm.Get("code_verifier")
		valid := a.Challenge == "" && verifier == ""
		if a.Challenge != "" && validVerifier(verifier) {
			if a.Method == "S256" {
				digest := sha256.Sum256([]byte(verifier))
				verifier = base64.RawURLEncoding.EncodeToString(digest[:])
			}
			valid = subtle.ConstantTimeCompare([]byte(verifier), []byte(a.Challenge)) == 1
		}
		if !valid || a.Client != c.ClientId || a.Redirect != r.PostForm.Get("redirect_uri") || s.now().UnixMilli() >= code.Expires {
			code = nil
		} else {
			err = delObj(ctx, sc.db, p.Pool.Id, "oauth-code", key)
		}
	}
	s.mu.Unlock()
	if err != nil {
		oauthError(w, 500, "server_error", "")
		return
	}
	if code == nil {
		oauthError(w, 400, "invalid_grant", "")
		return
	}
	u, err := s.loadUserByKey(ctx, sc, p, p.ukey(code.Username))
	if err != nil || u == nil || u.Disabled || u.sub() != code.Subject {
		oauthError(w, 400, "invalid_grant", "")
		return
	}
	res, err := s.complete(ctx, oauthSignIn(sc, p, c, u, code.Request, code.AuthTime))
	if err != nil {
		oauthError(w, 500, "server_error", "")
		return
	}
	writeJSON(w, 200, oauthTokens(res, code.Request.Scopes))
}

func oauthSignIn(sc scope, p *poolRecord, c *userPoolClient, u *user, a authorization, authTime int64) *signIn {
	return &signIn{sc: sc, p: p, c: c, u: u, authTime: time.Unix(authTime, 0), source: "TokenGeneration_HostedAuth", oauth: true, scopes: a.Scopes, nonce: a.Nonce}
}

func oauthTokens(res *authResult, scopes string) map[string]any {
	out := map[string]any{"access_token": res.AccessToken, "token_type": res.TokenType, "expires_in": res.ExpiresIn}
	if slices.Contains(strings.Fields(scopes), "openid") {
		out["id_token"] = res.IdToken
	}
	if res.RefreshToken != "" {
		out["refresh_token"] = res.RefreshToken
	}
	return out
}

type browserSession struct {
	Username, Subject, Provider string
	AuthTime, Expires           int64
}

const browserCookie = "cognito_session"

func (s *Service) hostedSession(r *http.Request, sc scope, p *poolRecord, c *userPoolClient, a authorization) *signIn {
	cookie, err := r.Cookie(browserCookie)
	if err != nil {
		return nil
	}
	session, err := getObj[browserSession](r.Context(), sc.db, p.Pool.Id, "hosted-session", cookie.Value)
	if err != nil || session == nil || s.now().Unix() >= session.Expires {
		return nil
	}
	if a.Provider != "" && a.Provider != session.Provider || len(c.SupportedIdentityProviders) > 0 && !slices.Contains(c.SupportedIdentityProviders, session.Provider) {
		return nil
	}
	u, err := s.loadUserByKey(r.Context(), sc, p, p.ukey(session.Username))
	if err != nil || u == nil || u.Disabled || u.sub() != session.Subject || (u.Status != statusConfirmed && u.Status != "EXTERNAL_PROVIDER") {
		return nil
	}
	signIn := oauthSignIn(sc, p, c, u, a, session.AuthTime)
	signIn.reuseBrowserSession = true
	return signIn
}

func (s *Service) finishAuthorization(w http.ResponseWriter, r *http.Request, in *signIn, a authorization) {
	target, _ := url.Parse(a.Redirect)
	values := url.Values{}
	if a.State != "" {
		values.Set("state", a.State)
	}
	if a.Response == "code" {
		code := s.token(32)
		if err := putObj(r.Context(), in.sc.db, in.p.Pool.Id, "oauth-code", code, authorizationCode{
			Request: a, Username: in.u.Username, Subject: in.u.sub(), AuthTime: in.authTime.Unix(), Expires: s.now().Add(5 * time.Minute).UnixMilli(),
		}); err != nil {
			oauthError(w, 500, "server_error", "")
			return
		}
		query := target.Query()
		query.Set("code", code)
		if a.State != "" {
			query.Set("state", a.State)
		}
		target.RawQuery = query.Encode()
	} else {
		in.implicit = true
		res, err := s.complete(r.Context(), in)
		if err != nil {
			oauthError(w, 500, "server_error", "")
			return
		}
		for k, v := range oauthTokens(res, a.Scopes) {
			switch v := v.(type) {
			case string:
				values.Set(k, v)
			case int:
				values.Set(k, strconv.Itoa(v))
			}
		}
		target.Fragment, target.RawFragment = values.Encode(), values.Encode()
	}
	if !in.reuseBrowserSession {
		key := s.token(32)
		session := browserSession{Username: in.u.Username, Subject: in.u.sub(), Provider: firstOf(a.Provider, "COGNITO"),
			AuthTime: in.authTime.Unix(), Expires: s.now().Add(time.Hour).Unix()}
		if err := putObj(r.Context(), in.sc.db, in.p.Pool.Id, "hosted-session", key, session); err != nil {
			oauthError(w, 500, "server_error", "")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: browserCookie, Value: key, Path: "/" + in.p.Pool.Id + "/", MaxAge: 3600,
			HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, target.String(), http.StatusFound)
}

type hostedPage struct {
	Title, Error, Username, Step, Session, Base, Query, CSS, Logo string
	Providers                                                     []string
	Attributes                                                    []hostedField
	Options                                                       []hostedField
	SetupSecret                                                   string
}

type hostedField struct{ Name, Label string }

func (p *poolRecord) requiredHostedFields(u *user) []hostedField {
	var fields []hostedField
	for _, attr := range p.Pool.SchemaAttributes {
		if attr.Name == "sub" || attr.Required == nil || !*attr.Required || u != nil && u.Attrs[attr.Name] != "" {
			continue
		}
		if u == nil && (attr.Name == "email" || attr.Name == "phone_number") {
			continue
		}
		fields = append(fields, hostedField{attr.Name, strings.ReplaceAll(strings.TrimPrefix(attr.Name, "custom:"), "_", " ")})
	}
	return fields
}

var hostedTemplate = template.Must(template.New("hosted").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}}</title>{{if .CSS}}<link rel="stylesheet" href="{{.CSS}}">{{end}}</head>
<body class="background-customizable"><main>{{if .Logo}}<img class="logo-customizable" src="{{.Logo}}" alt="">{{end}}
<h1>{{.Title}}</h1>{{if .Error}}<p role="alert">{{.Error}}</p>{{end}}
{{if ne .Step "providers"}}<form method="post">
{{if .Session}}<input type="hidden" name="session" value="{{.Session}}">{{end}}
<label class="label-customizable">Username <input class="inputField-customizable" name="username" value="{{.Username}}" autocomplete="username" required></label>
{{if eq .Step "signup"}}<label>Email <input name="email" type="email" autocomplete="email"></label><label>Phone number <input name="phone_number" type="tel"></label>{{end}}
{{range .Attributes}}<label>{{.Label}} <input name="{{.Name}}" required></label>{{end}}
{{if .SetupSecret}}<p>Enter this setup key in your authenticator app <code>{{.SetupSecret}}</code></p>{{end}}
{{if .Options}}<label>Verification method <select name="answer">{{range .Options}}<option value="{{.Name}}">{{.Label}}</option>{{end}}</select></label>{{end}}
{{if or (eq .Step "confirm") (eq .Step "reset") (eq .Step "mfa") (eq .Step "setup")}}<label>Code <input name="code" autocomplete="one-time-code" required></label>{{end}}
{{if or (eq .Step "login") (eq .Step "signup") (eq .Step "reset") (eq .Step "newPassword")}}<label class="label-customizable">Password <input class="inputField-customizable" name="password" type="password" required></label>{{end}}
<button class="submitButton-customizable" type="submit">{{.Title}}</button></form>{{end}}
{{if eq .Step "login"}}<a href="{{.Base}}/signup?{{.Query}}">Sign up</a>
<a href="{{.Base}}/forgotPassword?{{.Query}}">Forgot your password?</a>{{end}}
{{if or (eq .Step "login") (eq .Step "providers")}}
{{range .Providers}}<p><a href="{{$.Base}}/oauth2/authorize?{{$.Query}}&amp;identity_provider={{.}}">Sign in with {{.}}</a></p>{{end}}{{end}}
</main></body></html>`))

func (s *Service) hosted(w http.ResponseWriter, r *http.Request, poolID, route string) {
	ctx, q := r.Context(), r.URL.Query()
	sc, p, err := s.findPool(ctx, poolID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	c, err := getObj[userPoolClient](ctx, sc.db, poolID, "client", q.Get("client_id"))
	if err != nil || c == nil {
		oauthError(w, 400, "invalid_client", "")
		return
	}
	base := "/" + poolID
	if route == "logout" {
		if cookie, err := r.Cookie(browserCookie); err == nil {
			if err := delObj(ctx, sc.db, poolID, "hosted-session", cookie.Value); err != nil {
				oauthError(w, 500, "server_error", "")
				return
			}
		}
		http.SetCookie(w, &http.Cookie{Name: browserCookie, Path: base + "/", MaxAge: -1, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
		if target := q.Get("logout_uri"); target != "" {
			u, err := url.Parse(target)
			if err != nil || !validCallback(u) || !slices.Contains(c.LogoutURLs, target) {
				oauthError(w, 400, "invalid_request", "Invalid logout URI.")
				return
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
	}
	a, bad := parseAuthorization(c, q)
	if bad != "" {
		oauthError(w, 400, bad, "")
		return
	}
	if route == "oauth2/authorize" || route == "logout" {
		if route == "oauth2/authorize" && q.Get("prompt") != "login" {
			if existing := s.hostedSession(r, sc, p, c, a); existing != nil {
				s.finishAuthorization(w, r, existing, a)
				return
			}
			if q.Get("prompt") == "none" {
				target, _ := url.Parse(a.Redirect)
				query := target.Query()
				query.Set("error", "login_required")
				if a.State != "" {
					query.Set("state", a.State)
				}
				target.RawQuery = query.Encode()
				http.Redirect(w, r, target.String(), http.StatusFound)
				return
			}
		}
		if a.Provider != "" && a.Provider != "COGNITO" {
			s.beginFederation(w, r, sc, p, c, a)
			return
		}
		if len(c.SupportedIdentityProviders) > 0 && !slices.Contains(c.SupportedIdentityProviders, "COGNITO") {
			if len(c.SupportedIdentityProviders) == 1 {
				a.Provider = c.SupportedIdentityProviders[0]
				s.beginFederation(w, r, sc, p, c, a)
				return
			}
		}
		http.Redirect(w, r, base+"/login?"+q.Encode(), http.StatusFound)
		return
	}
	providerOnly := len(c.SupportedIdentityProviders) > 0 && !slices.Contains(c.SupportedIdentityProviders, "COGNITO")
	if providerOnly && (route != "login" || r.Method != http.MethodGet) {
		oauthError(w, 400, "unauthorized_client", "")
		return
	}
	nav := r.URL.Query()
	nav.Del("identity_provider")
	page := hostedPage{Step: route, Base: base, Query: nav.Encode(), Username: q.Get("username")}
	switch route {
	case "login":
		page.Title = "Sign in"
		if providerOnly {
			page.Step = "providers"
		}
	case "signup":
		page.Title = "Sign up"
		page.Attributes = p.requiredHostedFields(nil)
	case "confirm", "confirmUser":
		page.Title, page.Step = "Confirm account", "confirm"
	case "forgotPassword":
		page.Title = "Reset password"
	}
	if q.Get("step") == "reset" && route == "forgotPassword" {
		page.Step = "reset"
	}
	branding := url.Values{"client_id": {c.ClientId}}
	page.CSS = base + "/branding.css?" + branding.Encode()
	page.Logo = s.hostedLogo(ctx, sc, p, c)
	for _, provider := range c.SupportedIdentityProviders {
		if provider != "COGNITO" {
			page.Providers = append(page.Providers, provider)
		}
	}
	if r.Method == http.MethodPost {
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" || !sameFormOrigin(r) {
			oauthError(w, 403, "invalid_request", "Invalid form origin.")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if err := r.ParseForm(); err != nil {
			oauthError(w, 400, "invalid_request", "")
			return
		}
		name, password, code := r.PostForm.Get("username"), r.PostForm.Get("password"), r.PostForm.Get("code")
		page.Username = name
		hash := secretHashOf(c, name)
		switch page.Step {
		case "login":
			var out *authOutput
			out, err = s.hostedAuthentication(ctx, r, sc, p, c, a, name, password)
			if err == nil && out.hosted != nil {
				s.finishAuthorization(w, r, out.hosted, a)
				return
			}
			id := r.PostForm.Get("session")
			if err == nil {
				id = out.Session
			}
			if id != "" {
				pageErr := s.hostedChallengePage(ctx, &page, sc, p, c, a, id)
				if err == nil {
					err = pageErr
				}
			}

		case "signup":
			var attrs []attributeType
			keys := []string{"email", "phone_number"}
			for _, field := range page.Attributes {
				keys = append(keys, field.Name)
			}
			for _, key := range keys {
				if value := r.PostForm.Get(key); value != "" {
					attrs = append(attrs, attributeType{Name: key, Value: value})
				}
			}
			var out *signUpOutput
			out, err = s.signUp(ctx, &signUpInput{ClientId: c.ClientId, Username: name, Password: password, SecretHash: hash, UserAttributes: attrs})
			if err == nil {
				q.Set("username", name)
				next := "/confirm"
				if out.UserConfirmed {
					next = "/login"
				}
				http.Redirect(w, r, base+next+"?"+q.Encode(), http.StatusSeeOther)
				return
			}
		case "confirm":
			_, err = s.confirmSignUp(ctx, &confirmSignUpInput{ClientId: c.ClientId, Username: name, ConfirmationCode: code, SecretHash: hash})
			if err == nil {
				http.Redirect(w, r, base+"/login?"+q.Encode(), http.StatusSeeOther)
				return
			}
		case "forgotPassword":
			_, err = s.forgotPassword(ctx, &resendInput{ClientId: c.ClientId, Username: name, SecretHash: hash})
			if err == nil {
				q.Set("step", "reset")
				q.Set("username", name)
				http.Redirect(w, r, base+"/forgotPassword?"+q.Encode(), http.StatusSeeOther)
				return
			}
		case "reset":
			_, err = s.confirmForgotPassword(ctx, &confirmForgotInput{ClientId: c.ClientId, Username: name, ConfirmationCode: code, Password: password, SecretHash: hash})
			if err == nil {
				q.Del("step")
				http.Redirect(w, r, base+"/login?"+q.Encode(), http.StatusSeeOther)
				return
			}
		}
		if err != nil {
			page.Error = err.Error()
		}
	} else if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(405)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	hostedTemplate.Execute(w, page)
}

func sameFormOrigin(r *http.Request) bool {
	raw := r.Header.Get("Origin")
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return err == nil && u.Host == r.Host && u.Scheme == scheme
}

func (s *Service) hostedAuthentication(ctx context.Context, r *http.Request, sc scope, p *poolRecord, c *userPoolClient, a authorization, name, password string) (*authOutput, error) {
	if id := r.PostForm.Get("session"); id != "" {
		sess, err := s.loadSession(ctx, sc, id)
		if err != nil {
			return nil, err
		}
		if sess.Hosted == nil || *sess.Hosted != a {
			return nil, notAuthorized("Invalid session for the user.")
		}
		code := r.PostForm.Get("code")
		if sess.Kind == chMFASetup {
			if _, err := s.verifySoftwareToken(ctx, &verifySoftwareTokenInput{Session: id, UserCode: code}); err != nil {
				return nil, err
			}
		}
		responses := map[string]string{"USERNAME": sess.Username, "SECRET_HASH": secretHashOf(c, sess.Username),
			"SMS_MFA_CODE": code, "SOFTWARE_TOKEN_MFA_CODE": code, "NEW_PASSWORD": password, "ANSWER": r.PostForm.Get("answer")}
		if sess.Kind == chNewPass {
			for _, attr := range p.Pool.SchemaAttributes {
				if value := r.PostForm.Get(attr.Name); value != "" {
					responses["userAttributes."+strings.TrimPrefix(attr.Name, "custom:")] = value
				}
			}
		}
		return s.respond(ctx, sc, p, c, &respondInput{Session: id, ChallengeName: sess.Kind, ChallengeResponses: responses})
	}
	u, err := s.findUser(ctx, sc, p, name)
	if err != nil {
		return nil, err
	}
	st := &authState{sc: sc, p: p, c: c, u: u, sess: &session{Username: name, AuthTime: s.now().Unix(), Hosted: &a, RiskIP: requestIP(context.WithValue(ctx, remoteAddrKey{}, r.RemoteAddr))}}
	if u == nil {
		u, err = s.migrate(ctx, st, name, password, "UserMigration_Authentication")
		if err != nil {
			return nil, err
		}
		st.u = u
	}
	if u != nil {
		st.sess.Username = u.Username
	}
	return s.passwordAuth(ctx, st, password)
}

func (s *Service) hostedChallengePage(ctx context.Context, page *hostedPage, sc scope, p *poolRecord, c *userPoolClient, a authorization, id string) error {
	sess, err := s.loadSession(ctx, sc, id)
	if err != nil {
		return err
	}
	if sess.Hosted == nil || *sess.Hosted != a || sess.Pool != p.Pool.Id || sess.Client != c.ClientId {
		return notAuthorized("Invalid session for the user.")
	}
	page.Session, page.Username = id, sess.Username
	switch sess.Kind {
	case chSMS, chTOTP:
		page.Title, page.Step = "Enter verification code", "mfa"
	case chSelectMFA:
		page.Title, page.Step = "Choose a verification method", "selectMFA"
		page.Options = []hostedField{{chSMS, "Text message"}, {chTOTP, "Authenticator app"}}
	case chMFASetup:
		page.Title, page.Step = "Set up an authenticator", "setup"
		if len(sess.TOTPSecret) > 0 {
			page.SetupSecret = totpSecret(sess.TOTPSecret)
			return nil
		}
		out, err := s.associateSoftwareToken(ctx, &associateInput{Session: id})
		if err != nil {
			return err
		}
		page.SetupSecret = out.SecretCode
	case chNewPass:
		page.Title, page.Step = "Set your password", "newPassword"
		u, err := s.loadUserByKey(ctx, sc, p, p.ukey(sess.Username))
		if err != nil {
			return err
		}
		page.Attributes = p.requiredHostedFields(u)
	default:
		return invalidParam("This sign-in method is unavailable on this page.")
	}
	return nil
}

func (s *Service) consumeObject(ctx context.Context, sc scope, pool, kind, key string, dest any) error {
	var data []byte
	err := sc.db.QueryRowContext(ctx, `DELETE FROM cognito_objects WHERE pool_id = ? AND kind = ? AND key = ? RETURNING data`, pool, kind, key).Scan(&data)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dest)
}
