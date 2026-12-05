package cognito

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"gcp-local/pkg/aws/awslocal"
	"gcp-local/pkg/aws/protocol"
)

type hostedCode struct {
	pool, client, redirect string
	challenge              string
	expires                time.Time
	tokens                 *authResult
}

type hostedCodes struct {
	sync.Mutex
	codes map[string]hostedCode
}

var loginPage = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Sign in</title></head>
<body><h1>Sign in</h1>{{if .Error}}<p role="alert">{{.Error}}</p>{{end}}
<form method="post" action="{{.Action}}">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label>Username <input name="username" autocomplete="username" required></label>
<label>Password <input type="password" name="password" autocomplete="current-password" required></label>
<button type="submit">Sign in</button>
</form></body></html>`))

func (s *Service) serveAuthorize(w http.ResponseWriter, r *http.Request, poolID string) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		oauthError(w, 405, "invalid_request", "Use GET or POST.")
		return
	}
	ctx := r.Context()
	request := r.URL.Query()
	sc, p, err := s.findPool(ctx, poolID)
	if err != nil {
		oauthError(w, 400, "invalid_client", "")
		return
	}
	client, err := getObj[userPoolClient](ctx, sc.db, poolID, "client", request.Get("client_id"))
	if err != nil || client == nil || !client.AllowedOAuthFlowsUserPoolClient || !slices.Contains(client.AllowedOAuthFlows, "code") {
		oauthError(w, 400, "unauthorized_client", "")
		return
	}
	redirect := request.Get("redirect_uri")
	u, err := url.Parse(redirect)
	if err != nil || u.Hostname() == "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") || !slices.Contains(client.CallbackURLs, redirect) {
		oauthError(w, 400, "invalid_request", "redirect_uri must be a registered callback URL.")
		return
	}
	scopes := strings.Fields(request.Get("scope"))
	if len(scopes) == 0 {
		scopes = client.AllowedOAuthScopes
	}
	for _, scope := range scopes {
		if !slices.Contains(client.AllowedOAuthScopes, scope) {
			oauthError(w, 400, "invalid_scope", "")
			return
		}
	}
	if request.Get("response_type") != "code" {
		oauthError(w, 400, "unsupported_response_type", "")
		return
	}
	challenge := request.Get("code_challenge")
	if challenge != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(challenge)
		if request.Get("code_challenge_method") != "S256" || err != nil || len(decoded) != sha256.Size {
			oauthError(w, 400, "invalid_request", "Use a valid S256 code challenge.")
			return
		}
	}
	if len(scopes) == 0 {
		oauthError(w, 400, "invalid_scope", "")
		return
	}
	message := ""
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
		if err := r.ParseForm(); err != nil {
			oauthError(w, 400, "invalid_request", "")
			return
		}
		cookie, err := r.Cookie("aws-local-cognito-csrf")
		if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(r.PostForm.Get("csrf"))) != 1 {
			oauthError(w, 400, "invalid_request", "Reload the sign-in page and try again.")
			return
		}
		name := r.PostForm.Get("username")
		user, err := s.findUser(ctx, sc, p, name)
		if err == nil {
			st := &authState{sc: sc, p: p, c: client, u: user, sess: &session{Username: name, AuthTime: s.now().Unix()}, oauthScope: strings.Join(scopes, " ")}
			result, e := s.passwordAuth(ctx, st, r.PostForm.Get("password"))
			if e == nil && result.AuthenticationResult != nil {
				code := s.uuid()
				s.hosted.Lock()
				if s.hosted.codes == nil {
					s.hosted.codes = map[string]hostedCode{}
				}
				now := s.now()
				for key, c := range s.hosted.codes {
					if !now.Before(c.expires) {
						delete(s.hosted.codes, key)
					}
				}
				s.hosted.codes[code] = hostedCode{pool: poolID, client: client.ClientId, redirect: redirect, challenge: challenge, expires: now.Add(5 * time.Minute), tokens: result.AuthenticationResult}
				s.hosted.Unlock()
				query := u.Query()
				query.Set("code", code)
				query.Set("state", request.Get("state"))
				u.RawQuery = query.Encode()
				http.Redirect(w, r, u.String(), http.StatusSeeOther)
				return
			}
		}
		message = "Sign-in failed. Check the username, password, and user confirmation status."
	}
	csrf := s.uuid()
	http.SetCookie(w, &http.Cookie{Name: "aws-local-cognito-csrf", Value: csrf, Path: "/" + poolID + "/", MaxAge: 300, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	loginPage.Execute(w, struct{ Action, CSRF, Error string }{r.URL.RequestURI(), csrf, message})
}

func (s *Service) redeemCode(w http.ResponseWriter, r *http.Request, p *poolRecord, c *userPoolClient) {
	if !c.AllowedOAuthFlowsUserPoolClient || !slices.Contains(c.AllowedOAuthFlows, "code") {
		oauthError(w, 400, "unsupported_grant_type", "")
		return
	}
	key := r.PostForm.Get("code")
	s.hosted.Lock()
	code, ok := s.hosted.codes[key]
	ok = ok && code.pool == p.Pool.Id && code.client == c.ClientId && code.redirect == r.PostForm.Get("redirect_uri") && s.now().Before(code.expires)
	if ok && code.challenge != "" {
		verifier := r.PostForm.Get("code_verifier")
		hash := sha256.Sum256([]byte(verifier))
		ok = len(verifier) >= 43 && len(verifier) <= 128 && subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(hash[:])), []byte(code.challenge)) == 1
	}
	if ok {
		delete(s.hosted.codes, key)
	}
	s.hosted.Unlock()
	if !ok {
		oauthError(w, 400, "invalid_grant", "")
		return
	}
	tokens := code.tokens
	writeJSON(w, 200, map[string]any{"access_token": tokens.AccessToken, "id_token": tokens.IdToken, "expires_in": tokens.ExpiresIn, "token_type": "Bearer"})
}

// LoadBalancerClient resolves the local hosted UI and the client credentials
// available to a load balancer in the same account and region.
func (s *Service) LoadBalancerClient(ctx context.Context, account, region, arn, clientID, domain string) (string, string, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "cognito-idp" || a.Account != account || a.Region != region || !strings.HasPrefix(a.Resource, "userpool/") {
		return "", "", invalidParam("Invalid user pool ARN.")
	}
	id := strings.TrimPrefix(a.Resource, "userpool/")
	ctx = protocol.WithCaller(ctx, protocol.Caller{Account: account, Region: region})
	sc, p, err := s.findPool(ctx, id)
	if err != nil {
		return "", "", err
	}
	if sc.account != account || p.Pool.Domain != domain && p.Pool.CustomDomain != domain || domain == "" {
		return "", "", invalidParam("Invalid user pool domain.")
	}
	client, err := getObj[userPoolClient](ctx, sc.db, id, "client", clientID)
	if err != nil || client == nil || client.ClientSecret == "" {
		return "", "", invalidParam("A user pool client with a secret is required.")
	}
	return s.issuer(id), client.ClientSecret, nil
}
