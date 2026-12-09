package cognito

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"
	dsig "github.com/russellhaering/goxmldsig"
	"golang.org/x/oauth2"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type federationSession struct {
	Request                            authorization
	Nonce, UpstreamVerifier, RequestID string
	Expires                            int64
}

type externalIdentity struct {
	UserID       string `json:"userId"`
	ProviderName string `json:"providerName"`
	ProviderType string `json:"providerType"`
	Issuer       string `json:"issuer"`
	Primary      bool   `json:"primary"`
	DateCreated  string `json:"dateCreated"`
}

type providerTransport struct {
	tls, local *http.Transport
}

func (t providerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.User != nil {
		return nil, fmt.Errorf("provider URLs cannot contain credentials")
	}
	switch r.URL.Scheme {
	case "https":
		return t.tls.RoundTrip(r)
	case "http":
		return t.local.RoundTrip(r)
	default:
		return nil, fmt.Errorf("provider URLs must use HTTPS or local HTTP")
	}
}

var providerClient = &http.Client{Timeout: 15 * time.Second, Transport: providerTransport{
	tls: &http.Transport{},
	local: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			ip = ip.Unmap()
			if ip.IsLoopback() || ip.IsPrivate() {
				c, err := (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return c, nil
				}
			}
		}
		return nil, fmt.Errorf("plain HTTP provider must resolve to a local or private address")
	}},
}}

func providerURL(ctx context.Context, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, fmt.Errorf("invalid provider URL")
	}
	if u.Scheme == "https" {
		return u, nil
	}
	if u.Scheme == "http" {
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
		if err == nil && len(ips) > 0 && !slices.ContainsFunc(ips, func(ip netip.Addr) bool { ip = ip.Unmap(); return !ip.IsLoopback() && !ip.IsPrivate() }) {
			return u, nil
		}
	}
	return nil, fmt.Errorf("provider URLs must use HTTPS or local HTTP")
}

func readProvider(ctx context.Context, raw string) ([]byte, error) {
	if _, err := providerURL(ctx, raw); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	resp, err := providerClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("provider returned HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

func (s *Service) oidcSettings(ctx context.Context, idp *identityProvider) (oauth2.Config, *oidc.IDTokenVerifier, error) {
	d := idp.ProviderDetails
	issuer := firstOf(d["oidc_issuer"], d["issuer"])
	if issuer == "" && d["authorize_url"] != "" {
		u, err := providerURL(ctx, d["authorize_url"])
		if err != nil {
			return oauth2.Config{}, nil, err
		}
		issuer = u.Scheme + "://" + u.Host
	}
	if issuer == "" {
		switch idp.ProviderType {
		case "Google":
			issuer = "https://accounts.google.com"
		case "SignInWithApple":
			issuer = "https://appleid.apple.com"
		}
	}
	cfg := oauth2.Config{ClientID: d["client_id"], ClientSecret: d["client_secret"], Scopes: strings.Fields(d["authorize_scopes"])}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{"openid"}
	}
	var discovery struct {
		Issuer        string `json:"issuer"`
		Authorization string `json:"authorization_endpoint"`
		Token         string `json:"token_endpoint"`
		JWKS          string `json:"jwks_uri"`
	}
	if _, err := providerURL(ctx, issuer); err != nil {
		return cfg, nil, err
	}
	if d["authorize_url"] == "" || d["token_url"] == "" || d["jwks_uri"] == "" {
		data, err := readProvider(ctx, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration")
		if err != nil {
			return cfg, nil, err
		}
		if err := json.Unmarshal(data, &discovery); err != nil || discovery.Issuer != issuer {
			return cfg, nil, fmt.Errorf("invalid OIDC discovery document")
		}
	}
	cfg.Endpoint.AuthURL = firstOf(d["authorize_url"], discovery.Authorization)
	cfg.Endpoint.TokenURL = firstOf(d["token_url"], discovery.Token)
	jwks := firstOf(d["jwks_uri"], discovery.JWKS)
	for _, raw := range []string{cfg.Endpoint.AuthURL, cfg.Endpoint.TokenURL, jwks} {
		if _, err := providerURL(ctx, raw); err != nil {
			return cfg, nil, err
		}
	}
	keys := oidc.NewRemoteKeySet(oidc.ClientContext(ctx, providerClient), jwks)
	return cfg, oidc.NewVerifier(issuer, keys, &oidc.Config{ClientID: cfg.ClientID, Now: s.now}), nil
}

func (s *Service) samlProvider(ctx context.Context, p *poolRecord, idp *identityProvider) (*saml.ServiceProvider, error) {
	id := idp.ProviderDetails
	data := []byte(id["MetadataFile"])
	if len(data) == 0 {
		var err error
		data, err = readProvider(ctx, id["MetadataURL"])
		if err != nil {
			return nil, err
		}
	}
	meta, err := samlsp.ParseMetadata(data)
	if err != nil {
		return nil, err
	}
	acs, err := url.Parse(s.issuer(p.Pool.Id) + "/saml2/idpresponse")
	if err != nil {
		return nil, err
	}
	return &saml.ServiceProvider{EntityID: "urn:amazon:cognito:sp:" + p.Pool.Id, AcsURL: *acs, IDPMetadata: meta,
		Clock: dsig.NewFakeClockAt(s.now())}, nil
}

func (s *Service) beginFederation(w http.ResponseWriter, r *http.Request, sc scope, p *poolRecord, c *userPoolClient, a authorization) {
	ctx := r.Context()
	idp, err := getObj[identityProvider](ctx, sc.db, p.Pool.Id, "idp", a.Provider)
	if err != nil || idp == nil || !slices.Contains(c.SupportedIdentityProviders, a.Provider) {
		oauthError(w, 400, "invalid_request", "Identity provider is unavailable.")
		return
	}
	state := s.token(24)
	session := federationSession{Request: a, Nonce: s.token(24), UpstreamVerifier: s.token(32), Expires: s.now().Add(5 * time.Minute).Unix()}
	var redirect string
	if idp.ProviderType == "SAML" {
		sp, err := s.samlProvider(ctx, p, idp)
		if err != nil {
			oauthError(w, 502, "server_error", "Could not load SAML metadata.")
			return
		}
		destination := sp.GetSSOBindingLocation(saml.HTTPRedirectBinding)
		if _, err := providerURL(ctx, destination); err != nil {
			oauthError(w, 502, "server_error", "Invalid SAML sign-in URL.")
			return
		}
		req, err := sp.MakeAuthenticationRequest(destination, saml.HTTPRedirectBinding, saml.HTTPPostBinding)
		if err != nil {
			oauthError(w, 502, "server_error", "Could not create SAML request.")
			return
		}
		req.ID = "id-" + s.token(24)
		target, err := req.Redirect(state, sp)
		if err != nil {
			oauthError(w, 502, "server_error", "Could not encode SAML request.")
			return
		}
		session.RequestID = req.ID
		redirect = target.String()
	} else {
		cfg, _, err := s.oidcSettings(ctx, idp)
		if err != nil {
			oauthError(w, 502, "server_error", "Could not load OIDC provider settings.")
			return
		}
		cfg.RedirectURL = s.issuer(p.Pool.Id) + "/oauth2/idpresponse"
		redirect = cfg.AuthCodeURL(state, oidc.Nonce(session.Nonce), oauth2.S256ChallengeOption(session.UpstreamVerifier))
	}
	if err := putObj(ctx, sc.db, p.Pool.Id, "federation", state, session); err != nil {
		oauthError(w, 500, "server_error", "")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "cognito_federation_" + state, Value: session.Nonce, HttpOnly: true, Secure: r.TLS != nil,
		SameSite: http.SameSiteLaxMode, Path: "/" + p.Pool.Id + "/oauth2/idpresponse", MaxAge: 300})
	http.Redirect(w, r, redirect, http.StatusFound)
}

func (s *Service) federationResponse(w http.ResponseWriter, r *http.Request, poolID, route string) {
	ctx := r.Context()
	isSAML := route == "saml2/idpresponse"
	if isSAML {
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	}
	if isSAML && r.Method != http.MethodPost || !isSAML && r.Method != http.MethodGet || r.ParseForm() != nil {
		oauthError(w, 400, "invalid_request", "")
		return
	}
	state := r.Form.Get("state")
	if isSAML {
		state = r.PostForm.Get("RelayState")
	}
	sc, p, err := s.findPool(ctx, poolID)
	if err != nil {
		oauthError(w, 400, "invalid_request", "")
		return
	}
	var fs federationSession
	if !isSAML {
		cookie, err := r.Cookie("cognito_federation_" + state)
		stored, loadErr := getObj[federationSession](ctx, sc.db, poolID, "federation", state)
		if err != nil || loadErr != nil || stored == nil || cookie.Value != stored.Nonce {
			oauthError(w, 400, "invalid_request", "Invalid federation session.")
			return
		}
	}
	if err := s.consumeObject(ctx, sc, poolID, "federation", state, &fs); err != nil || s.now().Unix() >= fs.Expires {
		oauthError(w, 400, "invalid_request", "Invalid federation session.")
		return
	}
	a := fs.Request
	c, err := getObj[userPoolClient](ctx, sc.db, poolID, "client", a.Client)
	if err != nil || c == nil || !slices.Contains(c.CallbackURLs, a.Redirect) || !slices.Contains(c.SupportedIdentityProviders, a.Provider) {
		oauthError(w, 400, "invalid_client", "")
		return
	}
	idp, err := getObj[identityProvider](ctx, sc.db, poolID, "idp", a.Provider)
	if err != nil || idp == nil || isSAML != (idp.ProviderType == "SAML") {
		oauthError(w, 400, "invalid_request", "")
		return
	}
	var subject, issuer string
	var values map[string]any
	if isSAML {
		subject, issuer, values, err = s.samlClaims(r, p, idp, fs)
	} else {
		subject, issuer, values, err = s.oidcClaims(r, p, idp, fs)
	}
	if err != nil || subject == "" {
		oauthError(w, 400, "invalid_grant", "Identity provider sign-in failed.")
		return
	}
	u, err := s.federatedUser(ctx, sc, p, idp, subject, issuer, values)
	if err != nil || u.Disabled {
		oauthError(w, 400, "access_denied", "")
		return
	}
	s.finishAuthorization(w, r, oauthSignIn(sc, p, c, u, a, s.now().Unix()), a)
}

func (s *Service) oidcClaims(r *http.Request, p *poolRecord, idp *identityProvider, fs federationSession) (string, string, map[string]any, error) {
	ctx := oidc.ClientContext(r.Context(), providerClient)
	cfg, verifier, err := s.oidcSettings(ctx, idp)
	if err != nil {
		return "", "", nil, err
	}
	cfg.RedirectURL = s.issuer(p.Pool.Id) + "/oauth2/idpresponse"
	token, err := cfg.Exchange(ctx, r.Form.Get("code"), oauth2.VerifierOption(fs.UpstreamVerifier))
	if err != nil {
		return "", "", nil, err
	}
	raw, _ := token.Extra("id_token").(string)
	id, err := verifier.Verify(ctx, raw)
	if err != nil {
		return "", "", nil, err
	}
	if id.Nonce != fs.Nonce {
		return "", "", nil, fmt.Errorf("OIDC nonce mismatch")
	}
	var values map[string]any
	err = id.Claims(&values)
	if err == nil {
		party, _ := values["azp"].(string)
		if (party != "" || len(id.Audience) > 1) && party != cfg.ClientID {
			err = fmt.Errorf("OIDC authorized party mismatch")
		}
	}
	return id.Subject, id.Issuer, values, err
}

func (s *Service) samlClaims(r *http.Request, p *poolRecord, idp *identityProvider, fs federationSession) (string, string, map[string]any, error) {
	sp, err := s.samlProvider(r.Context(), p, idp)
	if err != nil {
		return "", "", nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(r.PostForm.Get("SAMLResponse"))
	if err != nil {
		return "", "", nil, err
	}
	assertion, err := sp.ParseXMLResponse(raw, []string{fs.RequestID}, sp.AcsURL)
	if err != nil {
		return "", "", nil, err
	}
	if assertion.Subject == nil || assertion.Subject.NameID == nil {
		return "", "", nil, fmt.Errorf("SAML subject is missing")
	}
	values := map[string]any{}
	for _, stmt := range assertion.AttributeStatements {
		for _, attr := range stmt.Attributes {
			if len(attr.Values) > 0 {
				values[attr.Name] = attr.Values[0].Value
			}
		}
	}
	return assertion.Subject.NameID.Value, assertion.Issuer.Value, values, nil
}

func (s *Service) federatedUser(ctx context.Context, sc scope, p *poolRecord, idp *identityProvider, subject, issuer string, values map[string]any) (*user, error) {
	username := idp.ProviderName + "_" + subject
	s.mu.Lock()
	defer s.mu.Unlock()
	u, err := s.linkedUser(ctx, sc, p, idp, subject, values)
	if err != nil {
		return nil, err
	}
	linked := u != nil
	if !linked {
		u, err = s.loadUserByKey(ctx, sc, p, p.ukey(username))
		if err != nil {
			return nil, err
		}
	}
	created := u == nil
	if created {
		u = s.newUser(p, username, nil, "EXTERNAL_PROVIDER")
	}
	identity := externalIdentity{UserID: subject, ProviderName: idp.ProviderName, ProviderType: idp.ProviderType,
		Issuer: issuer, Primary: created, DateCreated: fmt.Sprint(s.now().UnixMilli())}
	exists := slices.ContainsFunc(u.Identities, func(i externalIdentity) bool {
		return i.UserID == subject && i.ProviderName == idp.ProviderName && i.Issuer == issuer
	})
	if !exists {
		if !created && !linked {
			return nil, notAuthorized("Federated identity conflicts with an existing user.")
		}
		u.Identities = append(u.Identities, identity)
	}
	if u.Disabled {
		return nil, notAuthorized("User is disabled.")
	}

	set := map[string]string{}
	for attr, claim := range idp.AttributeMapping {
		if v, ok := values[claim]; ok && v != nil {
			set[attr] = fmt.Sprint(v)
		}
	}
	if err := p.checkAttrs(set, u.Attrs, created); err != nil {
		return nil, err
	}
	if err := checkContact(set); err != nil {
		return nil, err
	}
	for k, v := range set {
		u.Attrs[k] = v
	}
	u.touch(s.now())
	return u, s.saveUser(ctx, sc, p, u)
}

type linkProviderUser struct {
	ProviderName, ProviderAttributeName, ProviderAttributeValue string
}
type linkProviderInput struct {
	UserPoolId                  string
	SourceUser, DestinationUser *linkProviderUser
}
type providerLink struct {
	Attribute, Value, Username, Subject string
}

func (s *Service) linkProvider(ctx context.Context, in *linkProviderInput) (*struct{}, error) {
	source, dest := in.SourceUser, in.DestinationUser
	if source == nil || dest == nil || dest.ProviderName != "Cognito" || source.ProviderAttributeValue == "" {
		return nil, invalidParam("Specify an external source identity and a Cognito destination user.")
	}
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, err := s.requireUser(ctx, sc, p, dest.ProviderAttributeValue)
	if err != nil {
		return nil, err
	}
	idp, err := getObj[identityProvider](ctx, sc.db, p.Pool.Id, "idp", source.ProviderName)
	if err != nil {
		return nil, err
	}
	if idp == nil {
		return nil, notFound("Identity provider %s does not exist.", source.ProviderName)
	}
	attribute := source.ProviderAttributeName
	if attribute == "Cognito_Subject" {
		existing, err := s.loadUserByKey(ctx, sc, p, p.ukey(idp.ProviderName+"_"+source.ProviderAttributeValue))
		if err != nil {
			return nil, err
		}
		if existing != nil && existing.sub() != u.sub() {
			return nil, invalidParam("The source identity already has a user profile.")
		}
	} else {
		if idp.ProviderType != "OIDC" && idp.ProviderType != "SAML" {
			return nil, invalidParam("Use Cognito_Subject to link this identity provider.")
		}
		attribute = idp.AttributeMapping[attribute]
		if attribute == "" {
			return nil, invalidParam("The source attribute must be mapped by the identity provider.")
		}
	}
	kind := "provider-link:" + idp.ProviderName
	key := attribute + "\x00" + source.ProviderAttributeValue
	old, err := getObj[providerLink](ctx, sc.db, p.Pool.Id, kind, key)
	if err != nil {
		return nil, err
	}
	if old != nil && old.Subject != u.sub() {
		return nil, invalidParam("The source identity is already linked.")
	}
	return &struct{}{}, putObj(ctx, sc.db, p.Pool.Id, kind, key, providerLink{
		Attribute: attribute, Value: source.ProviderAttributeValue, Username: u.Username, Subject: u.sub(),
	})
}

func (s *Service) linkedUser(ctx context.Context, sc scope, p *poolRecord, idp *identityProvider, subject string, claims map[string]any) (*user, error) {
	links, err := listObjs[providerLink](ctx, sc.db, p.Pool.Id, "provider-link:"+idp.ProviderName)
	if err != nil {
		return nil, err
	}
	var matched *providerLink
	for _, link := range links {
		value := subject
		if link.Attribute != "Cognito_Subject" {
			value = fmt.Sprint(claims[link.Attribute])
		}
		if value != link.Value {
			continue
		}
		if matched != nil && matched.Subject != link.Subject {
			return nil, notAuthorized("Federated identity matches multiple user profiles.")
		}
		matched = &link
	}
	if matched == nil {
		return nil, nil
	}
	u, err := s.loadUserByKey(ctx, sc, p, p.ukey(matched.Username))
	if err != nil {
		return nil, err
	}
	if u == nil || u.sub() != matched.Subject {
		return nil, notAuthorized("The linked user profile does not exist.")
	}
	return u, nil
}

func (s *Service) registerFederation() {
	protocol.Register(s.table, "AdminLinkProviderForUser", s.linkProvider)
}
