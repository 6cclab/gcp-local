package iam

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/gcp/delivery"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

// Access tokens for enforce mode (pkg/gcp/iamcheck). A service account key file
// exchanges a signed JWT for a token at the token endpoint (the key's
// token_uri, set with SetTokenURL); IAM Credentials' generateAccessToken
// gives one to a caller allowed to use the account. Both are the account's
// identity to every checked service.

// SetTokenURL makes new key files name url as their token_uri, the endpoint
// Google's libraries send the signed JWT to. Empty keeps Google's.
func (s *Service) SetTokenURL(url string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenURL = url
}

// Account resolves a service account name (projects/P/serviceAccounts/ID or
// EMAIL, the project possibly "-") to the canonical
// projects/P/serviceAccounts/EMAIL, where its policy is kept.
func (s *Service) Account(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, sa, err := s.findAccount(name)
	if err != nil {
		// A deleted account that can still be restored keeps its name, so
		// the check on an undelete finds where its policies would be.
		if ref, perr := parseAccountName(name); perr == nil && ref.ID != "" {
			if _, sa, ok := s.findDeleted(ref); ok {
				return "projects/" + sa.ProjectId + "/serviceAccounts/" + sa.Email, true
			}
		}
		return "", false
	}
	return "projects/" + sa.ProjectId + "/serviceAccounts/" + sa.Email, true
}

// jwtParts is a decoded JWT.
type jwtParts struct {
	header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	claims struct {
		Iss string  `json:"iss"`
		Exp float64 `json:"exp"`
	}
	signed, sig []byte
}

func parseJWT(token string) (*jwtParts, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	var j jwtParts
	for i, dst := range []any{&j.header, &j.claims} {
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[i], "="))
		if err != nil || json.Unmarshal(raw, dst) != nil {
			return nil, errors.New("unreadable JWT")
		}
	}
	sig, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[2], "="))
	if err != nil {
		return nil, errors.New("unreadable JWT signature")
	}
	j.signed, j.sig = []byte(parts[0]+"."+parts[1]), sig
	return &j, nil
}

// VerifyJWT checks a JWT signed with a service account's key (RS256, the key
// named by kid, the account by iss) that hasn't expired, and returns the
// account's email. Disabled keys and accounts fail.
func (s *Service) VerifyJWT(token string) (string, error) {
	j, err := parseJWT(token)
	if err != nil {
		return "", err
	}
	if j.header.Alg != "RS256" || j.header.Kid == "" || j.claims.Iss == "" {
		return "", errors.New("the JWT needs alg RS256, a kid and an iss")
	}
	if !s.now().Before(time.Unix(int64(j.claims.Exp), 0)) {
		return "", errors.New("the JWT has expired")
	}
	s.mu.Lock()
	_, sa, err := s.findAccount("projects/-/serviceAccounts/" + j.claims.Iss)
	if err != nil {
		s.mu.Unlock()
		return "", err
	}
	_, key, err := s.loadKey(sa.Name + "/keys/" + j.header.Kid)
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	if sa.Disabled || key.Disabled {
		return "", errors.New("the service account or its key is disabled")
	}
	block, _ := pem.Decode(key.PublicKeyData)
	if block == nil {
		return "", errors.New("the key has no public half")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", err
	}
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return "", errors.New("the key isn't an RSA key")
	}
	sum := sha256.Sum256(j.signed)
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], j.sig); err != nil {
		return "", errors.New("the JWT signature doesn't match the key")
	}
	return sa.Email, nil
}

// TokenHandler is the OAuth token endpoint for key files (POST /token with
// grant_type=jwt-bearer and the signed JWT as assertion).
func (s *Service) TokenHandler(tokens *iamcheck.Tokens) http.Handler {
	fail := func(w http.ResponseWriter, desc string) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": desc})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || strings.TrimSuffix(r.URL.Path, "/") != "/token" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "error_description": "gcp-local's token endpoint is POST /token."})
			return
		}
		if err := r.ParseForm(); err != nil {
			fail(w, "Couldn't read the form body.")
			return
		}
		if g := r.PostForm.Get("grant_type"); g != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type",
				"error_description": "gcp-local's token endpoint supports urn:ietf:params:oauth:grant-type:jwt-bearer only, got " + strconv.Quote(g) + "."})
			return
		}
		email, err := s.VerifyJWT(r.PostForm.Get("assertion"))
		if err != nil {
			fail(w, "Invalid JWT: "+err.Error()+".")
			return
		}
		token, _, err := tokens.Issue(email, iamcheck.TokenLifetime)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": token, "token_type": "Bearer", "expires_in": int(iamcheck.TokenLifetime.Seconds()),
		})
	})
}

// credentialVerbs are the IAM Credentials API methods gcp-local serves, with
// the permission each needs on the service account.
var credentialVerbs = map[string]string{
	"generateAccessToken": "iam.serviceAccounts.getAccessToken",
	"signBlob":            "iam.serviceAccounts.signBlob",
	"signJwt":             "iam.serviceAccounts.signJwt",
	"generateIdToken":     "iam.serviceAccounts.getOpenIdToken",
}

// CredentialsHandler serves the IAM Credentials API: generateAccessToken,
// generateIdToken, signBlob and signJwt, as POST /v1/projects/-/serviceAccounts/EMAIL:VERB.
// The caller needs the method's permission on the account (the Service
// Account Token Creator role). A nil guard checks nothing.
func (s *Service) CredentialsHandler(tokens *iamcheck.Tokens, guard *iamcheck.Guard) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		var name, verb string
		if i := strings.LastIndex(path, ":"); i >= 0 {
			name, verb = path[:i], path[i+1:]
		}
		permission, known := credentialVerbs[verb]
		idToken := verb == "generateIdToken"
		if r.Method != http.MethodPost || !known || !strings.Contains(name, "/serviceAccounts/") {
			writeJSON(w, http.StatusNotImplemented, errBody(http.StatusNotImplemented, "UNIMPLEMENTED",
				"gcp-local's IAM Credentials API does POST /v1/projects/-/serviceAccounts/EMAIL:generateAccessToken, :generateIdToken, :signBlob and :signJwt only."))
			return
		}
		if unescaped, err := url.PathUnescape(name); err == nil {
			name = unescaped
		}
		canonical, found := s.Account(name)
		if !found {
			writeJSON(w, http.StatusNotFound, errBody(http.StatusNotFound, "NOT_FOUND", "Service account "+name+" does not exist."))
			return
		}
		if guard != nil {
			if e := guard.CheckHTTP(r, permission, canonical, []string{"serviceAccounts"}); e != nil {
				code, st := e.HTTPStatus()
				writeJSON(w, code, errBody(code, st, e.Error()))
				return
			}
		}
		if verb == "signBlob" || verb == "signJwt" {
			s.serveSign(w, r, verb, canonical)
			return
		}
		email := canonical[strings.LastIndex(canonical, "/")+1:]
		if idToken {
			var body struct {
				Audience string `json:"audience"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Audience == "" {
				writeJSON(w, http.StatusBadRequest, errBody(400, "INVALID_ARGUMENT", "Audience is required."))
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"token": delivery.MakeIDToken(s.idTokens, email, body.Audience, s.now())})
			return
		}
		lifetime := iamcheck.TokenLifetime
		var body struct {
			Lifetime string `json:"lifetime"`
		}
		if json.NewDecoder(r.Body).Decode(&body) == nil && body.Lifetime != "" {
			secs, err := strconv.ParseFloat(strings.TrimSuffix(body.Lifetime, "s"), 64)
			if err != nil || secs <= 0 || secs > 43200 {
				writeJSON(w, http.StatusBadRequest, errBody(http.StatusBadRequest, "INVALID_ARGUMENT",
					fmt.Sprintf("Invalid lifetime %q: use seconds between 1 and 43200, like \"3600s\".", body.Lifetime)))
				return
			}
			lifetime = time.Duration(secs * float64(time.Second))
		}
		token, expires, err := tokens.Issue(email, lifetime)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errBody(500, "INTERNAL", err.Error()))
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"accessToken": token, "expireTime": expires.UTC().Format(time.RFC3339)})
	})
}

func errBody(code int, status, msg string) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": msg, "status": status}}
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(body)
}
