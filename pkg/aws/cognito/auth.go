package cognito

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"

	wa "github.com/go-webauthn/webauthn/webauthn"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// Challenges a session can be waiting on.
const (
	chPassword  = "PASSWORD_VERIFIER"
	chNewPass   = "NEW_PASSWORD_REQUIRED"
	chSMS       = "SMS_MFA"
	chTOTP      = "SOFTWARE_TOKEN_MFA"
	chMFASetup  = "MFA_SETUP"
	chSelectMFA = "SELECT_MFA_TYPE"
	chCustom    = "CUSTOM_CHALLENGE"
)

type authOutput struct {
	AvailableChallenges  []string `json:"AvailableChallenges,omitempty"`
	hosted               *signIn
	ChallengeName        string            `json:"ChallengeName,omitempty"`
	Session              string            `json:"Session,omitempty"`
	ChallengeParameters  map[string]string `json:"ChallengeParameters,omitempty"`
	AuthenticationResult *authResult       `json:"AuthenticationResult,omitempty"`
}

// customRound is one turn of a custom auth challenge, as the Define trigger
// sees the history.
type customRound struct {
	ChallengeName     string `json:"challengeName"`
	ChallengeResult   bool   `json:"challengeResult"`
	ChallengeMetadata string `json:"challengeMetadata,omitempty"`
}

type srpSession struct {
	Key         string `json:"key"`
	SecretBlock string `json:"secretBlock"`
	UserID      string `json:"userId"`
	Fake        bool   `json:"fake,omitempty"`
}

// session is the state between a challenge and its response.
type session struct {
	Available         []string        `json:"available,omitempty"`
	Passkey           *wa.SessionData `json:"passkey,omitempty"`
	RiskEvent, RiskIP string
	RiskCompromised   bool
	RiskMFA           bool
	DeviceKey         string         `json:"deviceKey,omitempty"`
	DeviceVerified    bool           `json:"deviceVerified,omitempty"`
	Hosted            *authorization `json:"hosted,omitempty"`
	Kind              string         `json:"kind"`
	Pool              string         `json:"pool"`
	Client            string         `json:"client"`
	Username          string         `json:"username"` // as stored; the name the client typed when the user is unknown
	AuthTime          int64          `json:"authTime"`
	Expires           int64          `json:"expires"` // unix milliseconds

	SRP             *srpSession       `json:"srp,omitempty"`
	Code            string            `json:"code,omitempty"`
	CodeExpires     int64             `json:"codeExpires,omitempty"`
	Private         map[string]string `json:"private,omitempty"`
	CustomMeta      string            `json:"customMeta,omitempty"`
	History         []customRound     `json:"history,omitempty"`
	UserNotFound    bool              `json:"userNotFound,omitempty"`
	PasswordChanged bool              `json:"passwordChanged,omitempty"`
	MFADone         bool              `json:"mfaDone,omitempty"`
	TOTPSecret      []byte            `json:"totpSecret,omitempty"`
	TOTPVerified    bool              `json:"totpVerified,omitempty"`
}

func (s *Service) saveSession(ctx context.Context, sc scope, c *userPoolClient, sess *session, id string) (string, error) {
	if id == "" {
		id = s.token(96)
	}
	life := time.Duration(c.AuthSessionValidity) * time.Minute
	if life <= 0 {
		life = 3 * time.Minute
	}
	sess.Pool, sess.Client = c.UserPoolId, c.ClientId
	sess.Expires = s.now().Add(life).UnixMilli()
	data, err := json.Marshal(sess)
	if err != nil {
		return "", err
	}
	_, err = sc.db.ExecContext(ctx, `INSERT OR REPLACE INTO cognito_sessions (session, pool_id, data, expires) VALUES (?, ?, ?, ?)`,
		id, c.UserPoolId, data, sess.Expires)
	return id, err
}

// loadSession reads a session without using it up.
func (s *Service) loadSession(ctx context.Context, sc scope, id string) (*session, error) {
	var data []byte
	err := sc.db.QueryRowContext(ctx, `SELECT data FROM cognito_sessions WHERE session = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notAuthorized("Invalid session for the user.")
	}
	if err != nil {
		return nil, err
	}
	sess := new(session)
	if err := json.Unmarshal(data, sess); err != nil {
		return nil, err
	}
	if s.now().UnixMilli() > sess.Expires {
		sc.db.ExecContext(ctx, `DELETE FROM cognito_sessions WHERE session = ?`, id)
		return nil, notAuthorized("Invalid session for the user, session is expired.")
	}
	return sess, nil
}

func (s *Service) dropSession(ctx context.Context, sc scope, id string) {
	sc.db.ExecContext(ctx, `DELETE FROM cognito_sessions WHERE session = ?`, id)
}

// secretHashOf is the SECRET_HASH a client with a secret sends: the base64
// HMAC-SHA256 of the username and client ID under the client secret.
func secretHashOf(c *userPoolClient, username string) string {
	mac := hmac.New(sha256.New, []byte(c.ClientSecret))
	mac.Write([]byte(username + c.ClientId))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// checkSecretHash verifies a client's SECRET_HASH when it has a secret.
func checkSecretHash(c *userPoolClient, username, given string) error {
	if c.ClientSecret == "" {
		return nil
	}
	if subtle.ConstantTimeCompare([]byte(given), []byte(secretHashOf(c, username))) != 1 {
		return notAuthorized("Unable to verify secret hash for client %s", c.ClientId)
	}
	return nil
}

// authState is a sign-in in progress.
type authState struct {
	sc   scope
	p    *poolRecord
	c    *userPoolClient
	u    *user
	sess *session
	meta map[string]string
	id   string // the session's ID when it has one already
}

type initiateAuthInput struct {
	UserContextData, ContextData *contextData
	UserPoolId                   string            `json:"UserPoolId"`
	AuthFlow                     string            `json:"AuthFlow"`
	ClientId                     string            `json:"ClientId"`
	AuthParameters               map[string]string `json:"AuthParameters"`
	ClientMetadata               map[string]string `json:"ClientMetadata"`
}

func (s *Service) initiateAuth(ctx context.Context, in *initiateAuthInput) (*authOutput, error) {
	sc, p, c, err := s.findClient(ctx, in.ClientId)
	if err != nil {
		return nil, err
	}
	if in.AuthFlow == "ADMIN_USER_PASSWORD_AUTH" || in.AuthFlow == "ADMIN_NO_SRP_AUTH" {
		return nil, invalidParam("Initiate Auth method not supported")
	}
	return s.startAuth(ctx, sc, p, c, in)
}

func (s *Service) adminInitiateAuth(ctx context.Context, in *initiateAuthInput) (*authOutput, error) {
	sc, p, c, err := s.poolAndClient(ctx, in.UserPoolId, in.ClientId)
	if err != nil {
		return nil, err
	}
	if in.AuthFlow == "USER_PASSWORD_AUTH" {
		return nil, invalidParam("Initiate Auth method not supported")
	}
	return s.startAuth(ctx, sc, p, c, in)
}

func (s *Service) startAuth(ctx context.Context, sc scope, p *poolRecord, c *userPoolClient, in *initiateAuthInput) (*authOutput, error) {
	flow := in.AuthFlow
	switch flow {
	case "ADMIN_NO_SRP_AUTH":
		flow = "ADMIN_USER_PASSWORD_AUTH"
	case "REFRESH_TOKEN":
		flow = "REFRESH_TOKEN_AUTH"
	case "USER_PASSWORD_AUTH", "ADMIN_USER_PASSWORD_AUTH", "USER_SRP_AUTH", "CUSTOM_AUTH", "REFRESH_TOKEN_AUTH", "USER_AUTH":
	default:
		return nil, invalidParam("1 validation error detected: Value '%s' at 'authFlow' failed to satisfy constraint: Member must satisfy enum value set: [ADMIN_NO_SRP_AUTH, USER_PASSWORD_AUTH, ADMIN_USER_PASSWORD_AUTH, USER_SRP_AUTH, REFRESH_TOKEN, REFRESH_TOKEN_AUTH, CUSTOM_AUTH]", in.AuthFlow)
	}
	if !c.flowAllowed(flow) {
		return nil, invalidParam("%s flow not enabled for this client", flow)
	}
	params := in.AuthParameters
	if flow == "REFRESH_TOKEN_AUTH" {
		token := params["REFRESH_TOKEN"]
		if token == "" {
			return nil, invalidParam("Missing required parameter REFRESH_TOKEN")
		}
		res, err := s.refresh(ctx, sc, p, c, token, params["SECRET_HASH"], false)
		return &authOutput{AuthenticationResult: res}, err
	}
	name := params["USERNAME"]
	if name == "" {
		return nil, invalidParam("Missing required parameter USERNAME")
	}
	if err := checkSecretHash(c, name, params["SECRET_HASH"]); err != nil {
		return nil, err
	}
	u, err := s.findUser(ctx, sc, p, name)
	if err != nil {
		return nil, err
	}
	st := &authState{sc: sc, p: p, c: c, u: u, meta: in.ClientMetadata,
		sess: &session{Username: name, DeviceKey: params["DEVICE_KEY"], RiskIP: requestIP(ctx, in.UserContextData, in.ContextData), AuthTime: s.now().Unix()}}
	if u == nil && (flow == "USER_PASSWORD_AUTH" || flow == "ADMIN_USER_PASSWORD_AUTH") {
		if u, err = s.migrate(ctx, st, name, params["PASSWORD"], "UserMigration_Authentication"); err != nil {
			return nil, err
		}
		st.u = u
	}
	if u == nil {
		if !c.preventExistence() {
			return nil, userNotFound()
		}
		st.sess.UserNotFound = true
	} else {
		st.sess.Username = u.Username
	}
	switch flow {
	case "USER_AUTH":
		return s.choiceAuth(ctx, st, params)
	case "USER_PASSWORD_AUTH", "ADMIN_USER_PASSWORD_AUTH":
		return s.passwordAuth(ctx, st, params["PASSWORD"])
	case "USER_SRP_AUTH":
		return s.srpStart(ctx, st, params["SRP_A"])
	}
	return s.customStart(ctx, st)
}

// migrate runs the UserMigration trigger for a user the pool doesn't have.
// It returns nil when there is no trigger or the function doesn't migrate.
func (s *Service) migrate(ctx context.Context, st *authState, name, password, source string) (*user, error) {
	ev := s.event(st.p, st.c.ClientId, source, name, object{"password": password, "validationData": nil, "clientMetadata": st.meta})
	resp, called, err := s.trigger(ctx, st.p, "UserMigration", ev)
	if err != nil || !called {
		return nil, err
	}
	attrs, ok := resp["userAttributes"].(object)
	if !ok {
		return nil, nil
	}
	status := firstOf(strOf(resp["finalUserStatus"]), statusConfirmed)
	u := s.newUser(st.p, name, stringMap(attrs), status)
	if password != "" {
		s.setPassword(st.p, u, password)
	}
	if err := s.saveUser(ctx, st.sc, st.p, u); err != nil {
		return nil, err
	}
	return u, nil
}

// wrongPassword is the error for any sign-in that fails on credentials.
func wrongPassword() error { return notAuthorized("Incorrect username or password.") }

// checkSignInState rejects users who can't sign in: disabled, unconfirmed,
// reset required, or past a temporary password's life.
func (s *Service) checkSignInState(st *authState) error {
	u := st.u
	switch {
	case u.Disabled:
		return notAuthorized("User is disabled.")
	case u.Status == statusUnconfirmed:
		return fail("UserNotConfirmedException", "User is not confirmed.")
	case u.Status == statusReset:
		return fail("PasswordResetRequiredException", "Password reset required for the user")
	case s.tempPasswordExpired(st.p, u):
		return notAuthorized("Temporary password has expired and must be reset by an administrator.")
	}
	return nil
}

func (s *Service) preAuthentication(ctx context.Context, st *authState) error {
	if st.u == nil {
		return nil
	}
	ev := s.event(st.p, st.c.ClientId, "PreAuthentication_Authentication", st.u.Username,
		object{"userAttributes": userAttrs(st.u), "validationData": nil, "userNotFound": false})
	_, _, err := s.trigger(ctx, st.p, "PreAuthentication", ev)
	return err
}

func (s *Service) passwordAuth(ctx context.Context, st *authState, password string) (*authOutput, error) {
	if st.u == nil {
		return nil, wrongPassword()
	}
	if st.u.Disabled && st.c.preventExistence() {
		return nil, wrongPassword()
	}
	if err := s.preAuthentication(ctx, st); err != nil {
		return nil, err
	}
	if st.u.Disabled {
		return nil, notAuthorized("User is disabled.")
	}
	st.sess.RiskCompromised = compromised(password)
	if !st.u.passwordMatches(password) {
		if err := s.evaluateRisk(ctx, st, false); err != nil {
			return nil, err
		}
		return nil, wrongPassword()
	}
	if err := s.checkSignInState(st); err != nil {
		return nil, err
	}
	return s.nextStep(ctx, st)
}

// srpStart answers USER_SRP_AUTH's first step with the PASSWORD_VERIFIER
// challenge. An unknown user gets a challenge too (when the client hides
// whether users exist), which no answer can satisfy.
func (s *Service) srpStart(ctx context.Context, st *authState, srpA string) (*authOutput, error) {
	var salt, verifier string
	if st.u != nil {
		salt, verifier = st.u.SRPSalt, st.u.SRPVerifier
	}
	return s.srpChallenge(ctx, st, srpA, chPassword, st.sess.Username, salt, verifier)
}

func (s *Service) srpChallenge(ctx context.Context, st *authState, srpA, kind, userID, saltHex, verifier string) (*authOutput, error) {
	A, ok := new(big.Int).SetString(srpA, 16)
	if !ok || new(big.Int).Mod(A, srpN).Sign() == 0 {
		return nil, invalidParam("SRP_A is invalid")
	}
	block := base64.StdEncoding.EncodeToString(s.read(64))
	sess := st.sess
	sess.Kind = kind
	sess.SRP = &srpSession{SecretBlock: block, UserID: userID}
	var salt, B *big.Int
	b := new(big.Int).SetBytes(s.read(64))
	if verifier == "" {
		sess.SRP.Fake = true
		salt = new(big.Int).SetBytes(s.read(16))
		B = srpServerB(new(big.Int).SetBytes(s.read(64)), b)
	} else {
		salt = hexToBig(saltHex)
		v := hexToBig(verifier)
		B = srpServerB(v, b)
		key, err := srpServerKey(v, A, b, B)
		if err != nil {
			return nil, invalidParam("SRP_A is invalid")
		}
		sess.SRP.Key = base64.StdEncoding.EncodeToString(key)
	}
	id, err := s.saveSession(ctx, st.sc, st.c, sess, "")
	if err != nil {
		return nil, err
	}
	return &authOutput{ChallengeName: kind, Session: id, ChallengeParameters: map[string]string{
		"USER_ID_FOR_SRP": userID, "USERNAME": sess.Username, "SALT": salt.Text(16), "SRP_B": B.Text(16), "SECRET_BLOCK": block}}, nil
}

// verifyPasswordClaim checks the PASSWORD_VERIFIER response against the
// session's SRP key.
func (s *Service) verifyPasswordClaim(st *authState, resp map[string]string) error {
	return verifySRPClaim(st.sess.SRP, poolName(st.p.Pool.Id), resp)
}

func verifySRPClaim(sp *srpSession, group string, resp map[string]string) error {
	if sp == nil || sp.Fake || resp["PASSWORD_CLAIM_SECRET_BLOCK"] != sp.SecretBlock || resp["TIMESTAMP"] == "" {
		return wrongPassword()
	}
	key, err := base64.StdEncoding.DecodeString(sp.Key)
	if err != nil {
		return wrongPassword()
	}
	block, err := base64.StdEncoding.DecodeString(sp.SecretBlock)
	if err != nil {
		return wrongPassword()
	}
	want := srpSignature(key, group, sp.UserID, block, resp["TIMESTAMP"])
	if subtle.ConstantTimeCompare([]byte(want), []byte(resp["PASSWORD_CLAIM_SIGNATURE"])) != 1 {
		return wrongPassword()
	}
	return nil
}

type respondInput struct {
	UserPoolId         string            `json:"UserPoolId"`
	ClientId           string            `json:"ClientId"`
	ChallengeName      string            `json:"ChallengeName"`
	ChallengeResponses map[string]string `json:"ChallengeResponses"`
	Session            string            `json:"Session"`
	ClientMetadata     map[string]string `json:"ClientMetadata"`
}

func (s *Service) respondToAuthChallenge(ctx context.Context, in *respondInput) (*authOutput, error) {
	sc, p, c, err := s.findClient(ctx, in.ClientId)
	if err != nil {
		return nil, err
	}
	return s.respond(ctx, sc, p, c, in)
}

func (s *Service) adminRespondToAuthChallenge(ctx context.Context, in *respondInput) (*authOutput, error) {
	sc, p, c, err := s.poolAndClient(ctx, in.UserPoolId, in.ClientId)
	if err != nil {
		return nil, err
	}
	return s.respond(ctx, sc, p, c, in)
}

func (s *Service) respond(ctx context.Context, sc scope, p *poolRecord, c *userPoolClient, in *respondInput) (*authOutput, error) {
	if in.Session == "" {
		return nil, invalidParam("Missing required parameter Session")
	}
	sess, err := s.loadSession(ctx, sc, in.Session)
	if err != nil {
		return nil, err
	}
	if sess.Pool != p.Pool.Id || sess.Client != c.ClientId || sess.Kind != in.ChallengeName {
		return nil, notAuthorized("Invalid session for the user.")
	}
	resp := in.ChallengeResponses
	if resp == nil {
		resp = map[string]string{}
	}
	if err := checkSecretHash(c, firstOf(resp["USERNAME"], sess.Username), resp["SECRET_HASH"]); err != nil {
		return nil, err
	}
	st := &authState{sc: sc, p: p, c: c, sess: sess, meta: in.ClientMetadata, id: in.Session}
	if !sess.UserNotFound {
		if st.u, err = s.loadUserByKey(ctx, sc, p, p.ukey(sess.Username)); err != nil {
			return nil, err
		}
		if st.u == nil {
			return nil, notAuthorized("Invalid session for the user.")
		}
	}
	var out *authOutput
	switch sess.Kind {
	case chPassword:
		if err := s.verifyPasswordClaim(st, resp); err != nil {
			if riskErr := s.evaluateRisk(ctx, st, false); riskErr != nil {
				return nil, riskErr
			}
			return nil, err
		}
		if err := s.preAuthentication(ctx, st); err != nil {
			return nil, err
		}
		if err := s.checkSignInState(st); err != nil {
			return nil, err
		}
		out, err = s.nextStep(ctx, st)
	case chSelect:
		if !slices.Contains(sess.Available, resp["ANSWER"]) {
			return nil, invalidParam("Invalid authentication method.")
		}
		out, err = s.selectAuth(ctx, st, resp["ANSWER"], resp)
	case chChoicePassword:
		out, err = s.passwordAuth(ctx, st, resp["PASSWORD"])
	case chChoiceSRP:
		out, err = s.srpStart(ctx, st, resp["SRP_A"])
	case chPasskey:
		out, err = s.finishPasskey(ctx, st, resp["CREDENTIAL"])
	case chDeviceSRP, chDeviceVerifier:
		out, err = s.deviceChallenge(ctx, st, resp)
	case chNewPass:
		out, err = s.newPassword(ctx, st, resp)
	case chSMS:
		out, err = s.smsMFA(ctx, st, resp["SMS_MFA_CODE"])
	case chTOTP:
		out, err = s.totpMFA(ctx, st, resp["SOFTWARE_TOKEN_MFA_CODE"])
	case chSelectMFA:
		out, err = s.selectMFA(ctx, st, resp["ANSWER"])
	case chMFASetup:
		out, err = s.mfaSetup(ctx, st)
	case chCustom:
		out, err = s.customAnswer(ctx, st, resp["ANSWER"])
	default:
		return nil, invalidParam("Unsupported challenge %s", sess.Kind)
	}
	if err != nil {
		return nil, err
	}
	if out.hosted != nil || out.AuthenticationResult != nil || out.Session != in.Session {
		s.dropSession(ctx, sc, in.Session)
	}
	return out, nil
}

// challenge saves the session and answers with the challenge it waits for.
func (s *Service) challenge(ctx context.Context, st *authState, kind string, params map[string]string) (*authOutput, error) {
	st.sess.Kind = kind
	id, err := s.saveSession(ctx, st.sc, st.c, st.sess, "")
	if err != nil {
		return nil, err
	}
	return &authOutput{ChallengeName: kind, Session: id, ChallengeParameters: params}, nil
}

// nextStep moves a sign-in whose credentials are right to its next
// challenge, or to tokens.
func (s *Service) nextStep(ctx context.Context, st *authState) (*authOutput, error) {
	u := st.u
	if u.Status == statusForce && !st.sess.PasswordChanged {
		attrs := map[string]string{}
		for k, v := range u.Attrs {
			if k != "sub" {
				attrs[k] = v
			}
		}
		raw, _ := json.Marshal(attrs)
		var required []string
		for _, sa := range st.p.Pool.SchemaAttributes {
			if sa.Required != nil && *sa.Required && sa.Name != "sub" && u.Attrs[sa.Name] == "" {
				required = append(required, strings.TrimPrefix(sa.Name, "custom:"))
			}
		}
		reqRaw, _ := json.Marshal(nonNil(required))
		return s.challenge(ctx, st, chNewPass, map[string]string{"USER_ID_FOR_SRP": u.Username, "USERNAME": u.Username,
			"requiredAttributes": string(reqRaw), "userAttributes": string(raw)})
	}
	cfg, tracking := st.p.devices()
	d, known := u.Devices[st.sess.DeviceKey]
	if tracking && known && !st.sess.DeviceVerified {
		return s.challenge(ctx, st, chDeviceSRP, map[string]string{"USERNAME": u.Username, "DEVICE_KEY": d.DeviceKey})
	}
	if err := s.evaluateRisk(ctx, st, true); err != nil {
		return nil, err
	}
	skipMFA := !st.sess.RiskMFA && tracking && cfg.ChallengeRequiredOnNewDevice && known && d.Remembered && st.sess.DeviceVerified
	if !st.sess.MFADone && !skipMFA {
		out, err := s.mfaStep(ctx, st)
		if out != nil || err != nil {
			return out, err
		}
	}
	return s.finish(ctx, st)
}

// finish runs the PostAuthentication trigger and makes the tokens.
func (s *Service) finish(ctx context.Context, st *authState) (*authOutput, error) {
	_, tracking := st.p.devices()
	ev := s.event(st.p, st.c.ClientId, "PostAuthentication_Authentication", st.u.Username,
		object{"newDeviceUsed": tracking && !st.sess.DeviceVerified, "userAttributes": userAttrs(st.u), "clientMetadata": st.meta})
	if _, _, err := s.trigger(ctx, st.p, "PostAuthentication", ev); err != nil {
		return nil, err
	}
	if err := s.riskPassed(ctx, st); err != nil {
		return nil, err
	}
	if a := st.sess.Hosted; a != nil {
		return &authOutput{hosted: oauthSignIn(st.sc, st.p, st.c, st.u, *a, st.sess.AuthTime)}, nil
	}
	source := "TokenGeneration_Authentication"
	if st.sess.PasswordChanged {
		source = "TokenGeneration_NewPasswordChallenge"
	}
	res, err := s.complete(ctx, &signIn{sc: st.sc, p: st.p, c: st.c, u: st.u, source: source,
		authTime: time.Unix(st.sess.AuthTime, 0), meta: st.meta})
	if err != nil {
		return nil, err
	}
	res.NewDeviceMetadata, err = s.newDevice(ctx, st)
	if err != nil {
		return nil, err
	}
	return &authOutput{AuthenticationResult: res}, nil
}

// newPassword answers NEW_PASSWORD_REQUIRED.
func (s *Service) newPassword(ctx context.Context, st *authState, resp map[string]string) (*authOutput, error) {
	pw := resp["NEW_PASSWORD"]
	if pw == "" {
		return nil, invalidParam("Missing required parameter NEW_PASSWORD")
	}
	if msg := checkPassword(st.p.policy(), pw); msg != "" {
		return nil, invalidPassword(msg)
	}
	set := map[string]string{}
	for k, v := range resp {
		if name, ok := strings.CutPrefix(k, "userAttributes."); ok {
			set[name] = v
		}
	}
	delete(set, "email_verified")
	delete(set, "phone_number_verified")
	if err := st.p.checkAttrs(set, nil, false); err != nil {
		return nil, err
	}
	if err := checkContact(set); err != nil {
		return nil, err
	}
	for _, sa := range st.p.Pool.SchemaAttributes {
		if sa.Required != nil && *sa.Required && sa.Name != "sub" && st.u.Attrs[sa.Name] == "" && set[sa.Name] == "" {
			return nil, invalidParam("Missing required attribute %s", sa.Name)
		}
	}
	u, err := s.updateUser(ctx, st.sc, st.p, st.u.Username, func(u *user) error {
		if err := checkPasswordHistory(st.p, u, pw); err != nil {
			return err
		}
		s.setPassword(st.p, u, pw)
		u.Status = statusConfirmed
		for k, v := range set {
			u.Attrs[k] = v
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	st.u = u
	st.sess.PasswordChanged = true
	return s.nextStep(ctx, st)
}

// MFA.

func smsReady(u *user) bool {
	return u.SMSEnabled && u.Attrs["phone_number"] != "" && u.verified("phone_number")
}

func totpReady(u *user) bool { return u.TOTPEnabled && u.TOTPVerified && len(u.TOTPSecret) > 0 }

// mfaStep returns the MFA challenge a sign-in needs, or nil for none.
func (s *Service) mfaStep(ctx context.Context, st *authState) (*authOutput, error) {
	u := st.u
	mode := st.p.mfa()
	if st.sess.RiskMFA {
		mode = "ON"
	}
	if mode == "OFF" {
		return nil, nil
	}
	sms, tot := smsReady(u), totpReady(u)
	switch {
	case !sms && !tot && mode == "ON":
		can := []string{chTOTP}
		raw, _ := json.Marshal(can)
		return s.challenge(ctx, st, chMFASetup, map[string]string{"MFAS_CAN_SETUP": string(raw), "USER_ID_FOR_SRP": u.Username, "USERNAME": u.Username})
	case !sms && !tot:
		return nil, nil
	}
	pick := u.PreferredMFA
	switch {
	case sms && !tot:
		pick = chSMS
	case tot && !sms:
		pick = chTOTP
	case pick != chSMS && pick != chTOTP:
		raw, _ := json.Marshal([]string{chSMS, chTOTP})
		return s.challenge(ctx, st, chSelectMFA, map[string]string{"MFAS_CAN_CHOOSE": string(raw), "USER_ID_FOR_SRP": u.Username, "USERNAME": u.Username})
	}
	return s.mfaChallenge(ctx, st, pick)
}

func (s *Service) mfaChallenge(ctx context.Context, st *authState, kind string) (*authOutput, error) {
	u := st.u
	params := map[string]string{"USER_ID_FOR_SRP": u.Username, "USERNAME": u.Username}
	if kind == chSMS {
		code := s.code()
		to := recipientFor("phone_number", u.Attrs["phone_number"])
		if err := s.send(ctx, st.sc, st.p, st.c.ClientId, u, to, purposeAuthentication, code, st.meta); err != nil {
			return nil, err
		}
		st.sess.Code = code
		st.sess.CodeExpires = s.now().Add(mfaCodeLife).UnixMilli()
		params["CODE_DELIVERY_DELIVERY_MEDIUM"] = "SMS"
		params["CODE_DELIVERY_DESTINATION"] = mask(to.to)
	}
	return s.challenge(ctx, st, kind, params)
}

func (s *Service) selectMFA(ctx context.Context, st *authState, answer string) (*authOutput, error) {
	switch {
	case answer == chSMS && smsReady(st.u), answer == chTOTP && totpReady(st.u):
		return s.mfaChallenge(ctx, st, answer)
	}
	return nil, invalidParam("Invalid MFA type %q.", answer)
}

func (s *Service) smsMFA(ctx context.Context, st *authState, code string) (*authOutput, error) {
	if st.sess.Code == "" || s.now().UnixMilli() > st.sess.CodeExpires {
		return nil, fail("ExpiredCodeException", "Your software token has expired or is invalid.")
	}
	if subtle.ConstantTimeCompare([]byte(code), []byte(st.sess.Code)) != 1 {
		return nil, fail("CodeMismatchException", "Code mismatch")
	}
	st.sess.MFADone = true
	return s.nextStep(ctx, st)
}

func (s *Service) totpMFA(ctx context.Context, st *authState, code string) (*authOutput, error) {
	var matched bool
	_, err := s.updateUser(ctx, st.sc, st.p, st.u.Username, func(u *user) error {
		step, ok := checkTOTP(u.TOTPSecret, code, s.now())
		if !ok || step <= u.TOTPStep {
			return nil
		}
		u.TOTPStep, matched = step, true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, fail("CodeMismatchException", "Code mismatch")
	}
	st.sess.MFADone = true
	return s.nextStep(ctx, st)
}

// mfaSetup finishes MFA_SETUP once AssociateSoftwareToken and
// VerifySoftwareToken have run on the session.
func (s *Service) mfaSetup(ctx context.Context, st *authState) (*authOutput, error) {
	if !st.sess.TOTPVerified || len(st.sess.TOTPSecret) == 0 {
		return nil, invalidParam("User has not verified software token mfa")
	}
	u, err := s.updateUser(ctx, st.sc, st.p, st.u.Username, func(u *user) error {
		u.TOTPSecret, u.TOTPVerified, u.TOTPEnabled = st.sess.TOTPSecret, true, true
		u.PreferredMFA = chTOTP
		return nil
	})
	if err != nil {
		return nil, err
	}
	st.u = u
	st.sess.MFADone = true
	return s.nextStep(ctx, st)
}

// Custom authentication.

func (s *Service) customStart(ctx context.Context, st *authState) (*authOutput, error) {
	return s.defineStep(ctx, st)
}

func (s *Service) customEvent(st *authState, extra object) object {
	req := object{"userAttributes": object{}, "clientMetadata": st.meta, "userNotFound": st.sess.UserNotFound}
	if st.u != nil {
		req["userAttributes"] = userAttrs(st.u)
	}
	for k, v := range extra {
		req[k] = v
	}
	return req
}

// defineStep asks DefineAuthChallenge what comes next in a custom flow.
func (s *Service) defineStep(ctx context.Context, st *authState) (*authOutput, error) {
	history := make([]object, 0, len(st.sess.History))
	for _, h := range st.sess.History {
		r := object{"challengeName": h.ChallengeName, "challengeResult": h.ChallengeResult}
		if h.ChallengeMetadata != "" {
			r["challengeMetadata"] = h.ChallengeMetadata
		}
		history = append(history, r)
	}
	name := st.sess.Username
	ev := s.event(st.p, st.c.ClientId, "DefineAuthChallenge_Authentication", name, s.customEvent(st, object{"session": history}))
	resp, called, err := s.trigger(ctx, st.p, "DefineAuthChallenge", ev)
	if err != nil {
		return nil, err
	}
	if !called {
		return nil, invalidParam("Custom auth lambda trigger is not configured for the user pool.")
	}
	switch {
	case boolOf(resp["failAuthentication"]):
		return nil, wrongPassword()
	case boolOf(resp["issueTokens"]):
		if st.u == nil {
			return nil, wrongPassword()
		}
		if err := s.checkSignInState(st); err != nil {
			return nil, err
		}
		return s.nextStep(ctx, st)
	case strOf(resp["challengeName"]) == chCustom:
		return s.createStep(ctx, st)
	}
	return nil, fail("InvalidLambdaResponseException", "Invalid DefineAuthChallenge response: unsupported challengeName %q.", strOf(resp["challengeName"]))
}

func (s *Service) createStep(ctx context.Context, st *authState) (*authOutput, error) {
	history := make([]object, 0, len(st.sess.History))
	for _, h := range st.sess.History {
		history = append(history, object{"challengeName": h.ChallengeName, "challengeResult": h.ChallengeResult, "challengeMetadata": h.ChallengeMetadata})
	}
	ev := s.event(st.p, st.c.ClientId, "CreateAuthChallenge_Authentication", st.sess.Username,
		s.customEvent(st, object{"challengeName": chCustom, "session": history}))
	resp, called, err := s.trigger(ctx, st.p, "CreateAuthChallenge", ev)
	if err != nil {
		return nil, err
	}
	if !called {
		return nil, invalidParam("Custom auth lambda trigger is not configured for the user pool.")
	}
	params := stringMap(resp["publicChallengeParameters"])
	params["USERNAME"] = st.sess.Username
	st.sess.Private = stringMap(resp["privateChallengeParameters"])
	st.sess.CustomMeta = strOf(resp["challengeMetadata"])
	return s.challenge(ctx, st, chCustom, params)
}

func (s *Service) customAnswer(ctx context.Context, st *authState, answer string) (*authOutput, error) {
	ev := s.event(st.p, st.c.ClientId, "VerifyAuthChallengeResponse_Authentication", st.sess.Username,
		s.customEvent(st, object{"privateChallengeParameters": st.sess.Private, "challengeAnswer": answer}))
	resp, called, err := s.trigger(ctx, st.p, "VerifyAuthChallengeResponse", ev)
	if err != nil {
		return nil, err
	}
	if !called {
		return nil, invalidParam("Custom auth lambda trigger is not configured for the user pool.")
	}
	st.sess.History = append(st.sess.History, customRound{chCustom, boolOf(resp["answerCorrect"]), st.sess.CustomMeta})
	return s.defineStep(ctx, st)
}

func (s *Service) registerAuth() {
	protocol.Register(s.table, "InitiateAuth", s.initiateAuth)
	protocol.Register(s.table, "AdminInitiateAuth", s.adminInitiateAuth)
	protocol.Register(s.table, "RespondToAuthChallenge", s.respondToAuthChallenge)
	protocol.Register(s.table, "AdminRespondToAuthChallenge", s.adminRespondToAuthChallenge)
}
