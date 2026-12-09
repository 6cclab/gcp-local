package sts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const cognitoIdentityIssuer = "cognito-identity.amazonaws.com"

type WebIdentityOptions struct {
	ClientIDs     func(ctx context.Context, account, provider string) ([]string, error)
	UserPools     awslocal.TokenVerifier
	IdentityPools func(ctx context.Context, account, token string) error
	Endpoint      func() string
}

func (s *Service) SetWebIdentityOptions(opts WebIdentityOptions) {
	s.webIdentity.opts = opts
}

// SetLocalWebIdentity wires a hosted issuer whose discovery goes through the local edge.
func (s *Service) SetLocalWebIdentity(discovery func(string) string, clientIDs func(context.Context, string, string) ([]string, error), trust TrustAuthorizer, roleUsesLocalIssuer func(context.Context, string) bool) {
	s.webIdentity.localDiscovery = discovery
	s.webIdentity.localTrust = trust
	s.webIdentity.localRole = roleUsesLocalIssuer
	s.webIdentity.opts.ClientIDs = clientIDs
}

func (s *Service) requiresLocalWebIdentity(ctx context.Context, role, token string) bool {
	v := &s.webIdentity
	if v.localTrust == nil {
		return false
	}
	if v.localRole != nil && v.localRole(ctx, role) {
		return true
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		return false
	}
	issuer, _ := claims.GetIssuer()
	return v.localDiscovery != nil && v.localDiscovery(issuer) != ""
}

type cachedKeys struct {
	keys    jose.JSONWebKeySet
	expires time.Time
}

type webIdentityVerifier struct {
	opts           WebIdentityOptions
	localDiscovery func(string) string
	localTrust     TrustAuthorizer
	localRole      func(context.Context, string) bool
	mu             sync.Mutex
	cache          map[string]cachedKeys
}

func (s *Service) verifyWebIdentity(ctx context.Context, account, token string) (jwt.MapClaims, string, error) {
	v := &s.webIdentity
	claims := jwt.MapClaims{}
	parser := jwt.NewParser(jwt.WithValidMethods([]string{
		"RS256", "RS384", "RS512", "ES256", "ES384", "ES512",
	}), jwt.WithoutClaimsValidation())
	_, _, err := parser.ParseUnverified(token, claims)
	issuer, _ := claims.GetIssuer()
	subject, _ := claims.GetSubject()
	if err != nil || issuer == "" || subject == "" {
		return nil, "", invalidWebToken()
	}
	provider := issuerKey(issuer)
	audience, err := claims.GetAudience()
	if azp, ok := claims["azp"].(string); ok && azp != "" {
		audience = jwt.ClaimStrings{azp}
	}
	if err != nil || len(audience) == 0 {
		return nil, "", protocol.Errorf(400, "InvalidIdentityToken", "Incorrect token audience")
	}
	var localPool, awsIssuer string
	if issuer != cognitoIdentityIssuer {
		u, parseErr := url.Parse(issuer)
		if parseErr != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			(u.Scheme != "https" && u.Scheme != "http") {
			return nil, "", invalidWebToken()
		}
		localPool, awsIssuer = v.cognitoPool(account, issuer)
		clientIDs, err := v.clientIDs(ctx, account, provider)
		if err != nil && awsIssuer != "" && issuer != awsIssuer {
			awsProvider := issuerKey(awsIssuer)
			if ids, lookupErr := v.clientIDs(ctx, account, awsProvider); lookupErr == nil {
				clientIDs, err, provider = ids, nil, awsProvider
			}
		}
		if err != nil {
			return nil, "", protocol.Errorf(400, "InvalidIdentityToken", "No OpenIDConnect provider found in your account for %s", issuer)
		}
		if len(audience) != 1 || !slices.Contains(clientIDs, audience[0]) {
			return nil, "", protocol.Errorf(400, "InvalidIdentityToken", "Incorrect token audience")
		}
	}
	switch {
	case issuer == cognitoIdentityIssuer:
		if v.opts.IdentityPools == nil {
			return nil, "", verificationKeyError()
		}
		err = v.opts.IdentityPools(ctx, account, token)
	case localPool != "":
		if v.opts.UserPools == nil {
			return nil, "", verificationKeyError()
		}
		_, err = v.opts.UserPools.VerifyToken(ctx, localPool, token)
	default:
		_, err = parser.ParseWithClaims(token, claims, func(token *jwt.Token) (any, error) {
			return v.signingKeys(ctx, issuer, token, s.now)
		})
	}
	if err != nil && !errors.Is(err, jwt.ErrTokenExpired) {
		return nil, "", verificationKeyError()
	}
	now := s.now()
	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil {
		return nil, "", invalidWebToken()
	}
	if !now.Before(exp.Time) {
		return nil, "", protocol.Errorf(400, "ExpiredTokenException",
			"Token expired: current date/time %s must be before the expiration date/time %s",
			now.UTC().Format(time.RFC3339), exp.UTC().Format(time.RFC3339))
	}
	if err := jwt.NewValidator(jwt.WithTimeFunc(func() time.Time { return now })).Validate(claims); err != nil {
		return nil, "", invalidWebToken()
	}
	return claims, provider, nil
}

func invalidWebToken() error {
	return protocol.Errorf(400, "InvalidIdentityToken", "The web identity token is invalid.")
}

func verificationKeyError() error {
	return protocol.Errorf(400, "InvalidIdentityToken",
		"Couldn't retrieve verification key from your identity provider, please reference AssumeRoleWithWebIdentity documentation for requirements")
}

func issuerKey(issuer string) string {
	issuer = strings.TrimPrefix(strings.TrimPrefix(issuer, "https://"), "http://")
	return strings.TrimSuffix(issuer, "/")
}

func (v *webIdentityVerifier) clientIDs(ctx context.Context, account, provider string) ([]string, error) {
	if v.opts.ClientIDs == nil {
		return nil, errors.New("IAM OIDC provider lookup unavailable")
	}
	return v.opts.ClientIDs(ctx, account, provider)
}

func (v *webIdentityVerifier) cognitoPool(account, issuer string) (string, string) {
	u, err := url.Parse(issuer)
	if err != nil {
		return "", ""
	}
	pool := strings.TrimPrefix(u.Path, "/")
	region, _, ok := strings.Cut(pool, "_")
	if !ok || strings.Contains(pool, "/") {
		return "", ""
	}
	awsIssuer := "https://cognito-idp." + region + ".amazonaws.com/" + pool
	endpoint := ""
	if v.opts.Endpoint != nil {
		endpoint = strings.TrimSuffix(v.opts.Endpoint(), "/")
	}
	if endpoint == "" {
		endpoint = fmt.Sprintf("http://localhost:%d", awslocal.DefaultPort)
	}
	if issuer != awsIssuer && issuer != endpoint+"/"+pool {
		return "", ""
	}
	return awslocal.MakeARN("cognito-idp", region, account, "userpool/"+pool), awsIssuer
}

func (v *webIdentityVerifier) signingKeys(ctx context.Context, issuer string, token *jwt.Token, now func() time.Time) (jwt.VerificationKeySet, error) {
	v.mu.Lock()
	set := v.cache[issuer]
	v.mu.Unlock()
	if !now().Before(set.expires) {
		var discovery struct {
			Issuer string `json:"issuer"`
			JWKS   string `json:"jwks_uri"`
		}
		address := strings.TrimSuffix(issuer, "/") + "/.well-known/openid-configuration"
		if v.localDiscovery != nil {
			if local := v.localDiscovery(issuer); local != "" {
				address = local
			}
		}
		if err := fetchOIDC(ctx, address, &discovery); err != nil {
			return jwt.VerificationKeySet{}, err
		}
		if discovery.Issuer != issuer {
			return jwt.VerificationKeySet{}, errors.New("issuer metadata mismatch")
		}
		set = cachedKeys{}
		if err := fetchOIDC(ctx, discovery.JWKS, &set.keys); err != nil {
			return jwt.VerificationKeySet{}, err
		}
		set.expires = now().Add(time.Hour)
		v.mu.Lock()
		if v.cache == nil {
			v.cache = make(map[string]cachedKeys)
		}
		v.cache[issuer] = set
		v.mu.Unlock()
	}
	kid, _ := token.Header["kid"].(string)
	var keys jwt.VerificationKeySet
	for _, key := range set.keys.Keys {
		if key.IsPublic() && (kid == "" || key.KeyID == kid) &&
			(key.Use == "" || key.Use == "sig") && (key.Algorithm == "" || key.Algorithm == token.Method.Alg()) {
			keys.Keys = append(keys.Keys, key.Key)
		}
	}
	if len(keys.Keys) == 0 {
		return keys, errors.New("JWT signing key unavailable")
	}
	return keys, nil
}

func fetchOIDC(ctx context.Context, address string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	u := req.URL
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") ||
		host == "amazonaws.com" || strings.HasSuffix(host, ".amazonaws.com") ||
		host == "amazonaws.com.cn" || strings.HasSuffix(host, ".amazonaws.com.cn") {
		return errors.New("disallowed OIDC endpoint")
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{DialContext: dialer.DialContext}
	if u.Scheme == "http" {
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if ip.IsLoopback() || ip.IsPrivate() {
					conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
					if err == nil {
						return conn, nil
					}
				}
			}
			return nil, errors.New("HTTP OIDC endpoint must resolve to a reachable local or private IP")
		}
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("OIDC endpoint returned HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
