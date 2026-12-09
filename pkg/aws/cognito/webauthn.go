package cognito

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	wap "github.com/go-webauthn/webauthn/protocol"
	wa "github.com/go-webauthn/webauthn/webauthn"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const (
	chPasskey        = "WEB_AUTHN"
	chSelect         = "SELECT_CHALLENGE"
	chChoicePassword = "PASSWORD"
	chChoiceSRP      = "PASSWORD_SRP"
)

type webAuthnSettings struct{ RelyingPartyId, UserVerification, FactorConfiguration string }
type webAuthnInput struct {
	AccessToken, CredentialId, NextToken string
	MaxResults                           int
	Credential                           json.RawMessage
}
type passkeyDescription struct {
	CredentialId, FriendlyCredentialName, RelyingPartyId, AuthenticatorAttachment string
	AuthenticatorTransports                                                       []string
	CreatedAt                                                                     protocol.Time
}
type passkey struct {
	Description passkeyDescription
	Credential  wa.Credential
}
type registration struct {
	Session wa.SessionData
	Client  string
	Expires int64
}

func (u *user) WebAuthnID() []byte          { return []byte(u.sub()) }
func (u *user) WebAuthnName() string        { return u.Username }
func (u *user) WebAuthnDisplayName() string { return firstOf(u.Attrs["name"], u.Username) }
func (u *user) WebAuthnCredentials() []wa.Credential {
	var out []wa.Credential
	for _, pass := range u.Passkeys {
		out = append(out, pass.Credential)
	}
	return out
}

func (s *Service) passkeyRP(ctx context.Context, sc scope, p *poolRecord, c *userPoolClient) (*wa.WebAuthn, *webAuthnSettings, error) {
	mfa, err := getObj[mfaState](ctx, sc.db, p.Pool.Id, "mfa", p.Pool.Id)
	if err != nil {
		return nil, nil, err
	}
	cfg := &webAuthnSettings{}
	if mfa != nil && mfa.WebAuthn != nil {
		cfg = mfa.WebAuthn
	}
	edge, err := url.Parse(s.issuer(p.Pool.Id))
	if err != nil {
		return nil, nil, err
	}
	if ip, err := netip.ParseAddr(edge.Hostname()); err == nil && ip.IsLoopback() {
		port := edge.Port()
		edge.Host = "localhost"
		if port != "" {
			edge.Host = net.JoinHostPort("localhost", port)
		}
	}
	rp := strings.ToLower(firstOf(cfg.RelyingPartyId, edge.Hostname()))
	origins := []string{}
	for _, raw := range append([]string{edge.String()}, c.CallbackURLs...) {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
			continue
		}
		if host := u.Hostname(); host == rp || strings.HasSuffix(host, "."+rp) {
			origin := u.Scheme + "://" + u.Host
			if !slices.Contains(origins, origin) {
				origins = append(origins, origin)
			}
		}
	}
	if len(origins) == 0 {
		return nil, nil, invalidParam("No app client origin matches the passkey relying party.")
	}
	verification := wap.VerificationPreferred
	if cfg.UserVerification == "required" {
		verification = wap.VerificationRequired
	}
	r, err := wa.New(&wa.Config{RPID: rp, RPDisplayName: p.Pool.Name, RPOrigins: origins,
		AuthenticatorSelection: wap.AuthenticatorSelection{ResidentKey: wap.ResidentKeyRequirementRequired, UserVerification: verification}})
	if err != nil {
		return nil, nil, invalidParam("Invalid passkey relying party: %s", err)
	}
	return r, cfg, nil
}

func (s *Service) passkeyClient(ctx context.Context, t *callerToken) (*userPoolClient, error) {
	client, _ := t.claims["client_id"].(string)
	c, err := getObj[userPoolClient](ctx, t.sc.db, t.p.Pool.Id, "client", client)
	if err == nil && c == nil {
		err = clientNotFound(client)
	}
	return c, err
}

func (s *Service) startPasskey(ctx context.Context, in *webAuthnInput) (*struct {
	CredentialCreationOptions wap.PublicKeyCredentialCreationOptions
}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	c, err := s.passkeyClient(ctx, t)
	if err != nil {
		return nil, err
	}
	rp, _, err := s.passkeyRP(ctx, t.sc, t.p, c)
	if err != nil {
		return nil, err
	}
	exclude := []wap.CredentialDescriptor{}
	for _, cred := range t.u.WebAuthnCredentials() {
		exclude = append(exclude, cred.Descriptor())
	}
	options, session, err := rp.BeginRegistration(t.u, wa.WithExclusions(exclude), func(opts *wap.PublicKeyCredentialCreationOptions) error {
		opts.Challenge = s.read(32)
		return nil
	})
	if err != nil {
		return nil, err
	}
	record := registration{Session: *session, Client: c.ClientId, Expires: s.now().Add(5 * time.Minute).Unix()}
	err = putObj(ctx, t.sc.db, t.p.Pool.Id, "registration:"+t.u.sub(), session.Challenge, record)
	return &struct {
		CredentialCreationOptions wap.PublicKeyCredentialCreationOptions
	}{options.Response}, err
}

func (s *Service) completePasskey(ctx context.Context, in *webAuthnInput) (*struct{}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	c, err := s.passkeyClient(ctx, t)
	if err != nil {
		return nil, err
	}
	parsed, err := wap.ParseCredentialCreationResponseBytes(in.Credential)
	if err != nil {
		return nil, invalidParam("Invalid WebAuthn credential.")
	}
	rp, _, err := s.passkeyRP(ctx, t.sc, t.p, c)
	if err != nil {
		return nil, err
	}
	var record registration
	challenge := parsed.Response.CollectedClientData.Challenge
	if err := s.consumeObject(ctx, t.sc, t.p.Pool.Id, "registration:"+t.u.sub(), challenge, &record); err != nil || record.Client != c.ClientId || s.now().Unix() >= record.Expires {
		return nil, invalidParam("Invalid or expired registration challenge.")
	}
	cred, err := rp.CreateCredential(t.u, record.Session, parsed)
	if err != nil {
		return nil, invalidParam("Invalid WebAuthn credential.")
	}
	id := base64.RawURLEncoding.EncodeToString(cred.ID)
	_, err = s.updateUser(ctx, t.sc, t.p, t.u.Username, func(u *user) error {
		if u.sub() != t.u.sub() {
			return notAuthorized("Invalid access token.")
		}
		if slices.ContainsFunc(u.Passkeys, func(k passkey) bool { return k.Description.CredentialId == id }) {
			return fail("WebAuthnCredentialAlreadyExistsException", "Credential already exists.")
		}
		d := passkeyDescription{CredentialId: id, FriendlyCredentialName: "Passkey", RelyingPartyId: rp.Config.RPID,
			CreatedAt: protocol.At(s.now()), AuthenticatorAttachment: string(cred.Authenticator.Attachment), AuthenticatorTransports: []string{}}
		for _, transport := range cred.Transport {
			d.AuthenticatorTransports = append(d.AuthenticatorTransports, string(transport))
		}
		u.Passkeys = append(u.Passkeys, passkey{Description: d, Credential: *cred})
		return nil
	})
	return &struct{}{}, err
}

type passkeyList struct {
	Credentials []passkeyDescription
	NextToken   string `json:",omitempty"`
}

func (s *Service) listPasskeys(ctx context.Context, in *webAuthnInput) (*passkeyList, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	page, next, err := paginate(t.u.Passkeys, in.MaxResults, in.NextToken)
	out := &passkeyList{Credentials: []passkeyDescription{}, NextToken: next}
	for _, p := range page {
		out.Credentials = append(out.Credentials, p.Description)
	}
	return out, err
}
func (s *Service) deletePasskey(ctx context.Context, in *webAuthnInput) (*struct{}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, t.sc, t.p, t.u.Username, func(u *user) error {
		i := slices.IndexFunc(u.Passkeys, func(p passkey) bool { return p.Description.CredentialId == in.CredentialId })
		if i < 0 {
			return notFound("WebAuthn credential does not exist.")
		}
		u.Passkeys = slices.Delete(u.Passkeys, i, i+1)
		return nil
	})
	return &struct{}{}, err
}

func (s *Service) choiceAuth(ctx context.Context, st *authState, params map[string]string) (*authOutput, error) {
	var policy struct{ AllowedFirstAuthFactors []string }
	if st.p.Pool.Policies != nil {
		json.Unmarshal(st.p.Pool.Policies.SignInPolicy, &policy)
	}
	var available []string
	if len(policy.AllowedFirstAuthFactors) == 0 || slices.Contains(policy.AllowedFirstAuthFactors, "PASSWORD") {
		available = append(available, chChoicePassword, chChoiceSRP)
	}
	if slices.Contains(policy.AllowedFirstAuthFactors, chPasskey) && st.u != nil && len(st.u.Passkeys) > 0 {
		available = append(available, chPasskey)
	}
	if len(available) == 0 {
		return nil, notAuthorized("No authentication methods are available.")
	}
	if preferred := params["PREFERRED_CHALLENGE"]; slices.Contains(available, preferred) {
		return s.selectAuth(ctx, st, preferred, params)
	}
	st.sess.Available = available
	data, _ := json.Marshal(available)
	out, err := s.challenge(ctx, st, chSelect, map[string]string{"USERNAME": st.sess.Username, "AvailableChallenges": string(data)})
	if err == nil {
		out.AvailableChallenges = available
	}
	return out, err
}

func (s *Service) selectAuth(ctx context.Context, st *authState, choice string, params map[string]string) (*authOutput, error) {
	switch choice {
	case chChoicePassword:
		if password := params["PASSWORD"]; password != "" {
			return s.passwordAuth(ctx, st, password)
		}
		return s.challenge(ctx, st, chChoicePassword, map[string]string{"USERNAME": st.sess.Username})
	case chChoiceSRP:
		if a := params["SRP_A"]; a != "" {
			return s.srpStart(ctx, st, a)
		}
		return s.challenge(ctx, st, chChoiceSRP, map[string]string{"USERNAME": st.sess.Username})
	case chPasskey:
		rp, _, err := s.passkeyRP(ctx, st.sc, st.p, st.c)
		if err != nil {
			return nil, err
		}
		options, session, err := rp.BeginLogin(st.u, wa.WithChallenge(s.read(32)), wa.WithUserVerification(rp.Config.AuthenticatorSelection.UserVerification))
		if err != nil {
			return nil, invalidParam("No passkey is available.")
		}
		wire, err := json.Marshal(options.Response)
		if err != nil {
			return nil, err
		}
		st.sess.Passkey = session
		return s.challenge(ctx, st, chPasskey, map[string]string{"USERNAME": st.sess.Username, "CREDENTIAL_REQUEST_OPTIONS": string(wire)})
	}
	return nil, invalidParam("Invalid authentication method.")
}

func (s *Service) finishPasskey(ctx context.Context, st *authState, raw string) (*authOutput, error) {
	if st.sess.Passkey == nil || st.u == nil {
		return nil, wrongPassword()
	}
	rp, cfg, err := s.passkeyRP(ctx, st.sc, st.p, st.c)
	if err != nil {
		return nil, err
	}
	parsed, err := wap.ParseCredentialRequestResponseBytes([]byte(raw))
	if err != nil {
		return nil, wrongPassword()
	}
	if err := s.checkSignInState(st); err != nil {
		return nil, err
	}
	if st.u.Status != statusConfirmed {
		return nil, wrongPassword()
	}
	if err := s.preAuthentication(ctx, st); err != nil {
		return nil, err
	}
	verified := false
	updated, err := s.updateUser(ctx, st.sc, st.p, st.u.Username, func(u *user) error {
		credential, err := rp.ValidateLogin(u, *st.sess.Passkey, parsed)
		if err != nil || credential.Authenticator.CloneWarning {
			return wrongPassword()
		}
		i := slices.IndexFunc(u.Passkeys, func(p passkey) bool { return bytes.Equal(p.Credential.ID, credential.ID) })
		if i < 0 {
			return wrongPassword()
		}
		// Consume the assertion session even for authenticators with no counter.
		result, err := st.sc.db.ExecContext(ctx, `DELETE FROM cognito_sessions WHERE session=?`, st.id)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return notAuthorized("Invalid session for the user.")
		}
		u.Passkeys[i].Credential = *credential
		verified = credential.Flags.UserVerified
		return nil
	})
	if err != nil {
		return nil, err
	}
	st.u = updated
	if cfg.FactorConfiguration == "MULTI_FACTOR_WITH_USER_VERIFICATION" && verified {
		st.sess.MFADone = true
	}
	return s.nextStep(ctx, st)
}

func (s *Service) registerPasskeys() {
	protocol.Register(s.table, "StartWebAuthnRegistration", s.startPasskey)
	protocol.Register(s.table, "CompleteWebAuthnRegistration", s.completePasskey)
	protocol.Register(s.table, "ListWebAuthnCredentials", s.listPasskeys)
	protocol.Register(s.table, "DeleteWebAuthnCredential", s.deletePasskey)
}
