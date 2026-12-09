package cognito

import (
	"context"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type associateInput struct {
	AccessToken string `json:"AccessToken"`
	Session     string `json:"Session"`
}

type associateOutput struct {
	SecretCode string `json:"SecretCode"`
	Session    string `json:"Session,omitempty"`
}

// findSession finds a session by ID in any account.
func (s *Service) findSession(ctx context.Context, id string) (scope, *session, error) {
	for _, account := range s.accounts(ctx) {
		sc, err := s.scopeFor(account)
		if err != nil {
			return sc, nil, err
		}
		sess, err := s.loadSession(ctx, sc, id)
		if err == nil {
			return sc, sess, nil
		}
		if pe, ok := err.(*protocol.Error); !ok || pe.Message != "Invalid session for the user." {
			return sc, nil, err
		}
	}
	return scope{}, nil, notAuthorized("Invalid session for the user.")
}

func (s *Service) associateSoftwareToken(ctx context.Context, in *associateInput) (*associateOutput, error) {
	key := s.read(20)
	secret := totpSecret(key)
	if in.Session != "" {
		sc, sess, err := s.findSession(ctx, in.Session)
		if err != nil {
			return nil, err
		}
		if sess.Kind != chMFASetup {
			return nil, invalidParam("The session isn't waiting for MFA setup.")
		}
		_, _, c, err := s.findClient(ctx, sess.Client)
		if err != nil {
			return nil, err
		}
		sess.TOTPSecret, sess.TOTPVerified = key, false
		if _, err := s.saveSession(ctx, sc, c, sess, in.Session); err != nil {
			return nil, err
		}
		return &associateOutput{SecretCode: secret, Session: in.Session}, nil
	}
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, t.sc, t.p, t.u.Username, func(u *user) error {
		u.TOTPSecret, u.TOTPVerified, u.TOTPEnabled, u.TOTPStep = key, false, false, 0
		return nil
	})
	return &associateOutput{SecretCode: secret}, err
}

type verifySoftwareTokenInput struct {
	AccessToken        string `json:"AccessToken"`
	Session            string `json:"Session"`
	UserCode           string `json:"UserCode"`
	FriendlyDeviceName string `json:"FriendlyDeviceName"`
}

type verifySoftwareTokenOutput struct {
	Status  string `json:"Status"`
	Session string `json:"Session,omitempty"`
}

func enableTOTPFailed() error {
	return fail("EnableSoftwareTokenMFAException", "Code mismatch and fail enable Software Token MFA")
}

func (s *Service) verifySoftwareToken(ctx context.Context, in *verifySoftwareTokenInput) (*verifySoftwareTokenOutput, error) {
	if in.Session != "" {
		sc, sess, err := s.findSession(ctx, in.Session)
		if err != nil {
			return nil, err
		}
		if sess.Kind != chMFASetup || len(sess.TOTPSecret) == 0 {
			return nil, invalidParam("The session has no software token to verify. Call AssociateSoftwareToken first.")
		}
		if _, ok := checkTOTP(sess.TOTPSecret, in.UserCode, s.now()); !ok {
			return nil, enableTOTPFailed()
		}
		_, _, c, err := s.findClient(ctx, sess.Client)
		if err != nil {
			return nil, err
		}
		sess.TOTPVerified = true
		if _, err := s.saveSession(ctx, sc, c, sess, in.Session); err != nil {
			return nil, err
		}
		return &verifySoftwareTokenOutput{Status: "SUCCESS", Session: in.Session}, nil
	}
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, t.sc, t.p, t.u.Username, func(u *user) error {
		step, ok := checkTOTP(u.TOTPSecret, in.UserCode, s.now())
		if len(u.TOTPSecret) == 0 || !ok {
			return enableTOTPFailed()
		}
		u.TOTPVerified, u.TOTPStep = true, step
		if t.p.mfa() == "ON" {
			u.TOTPEnabled = true
			u.PreferredMFA = chTOTP
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &verifySoftwareTokenOutput{Status: "SUCCESS"}, nil
}

type mfaSettings struct {
	Enabled      bool `json:"Enabled"`
	PreferredMfa bool `json:"PreferredMfa"`
}

type setMFAPreferenceInput struct {
	AccessToken              string       `json:"AccessToken"`
	UserPoolId               string       `json:"UserPoolId"`
	Username                 string       `json:"Username"`
	SMSMfaSettings           *mfaSettings `json:"SMSMfaSettings"`
	SoftwareTokenMfaSettings *mfaSettings `json:"SoftwareTokenMfaSettings"`
}

// applyMFAPreference turns MFA types on and off for a user and picks the
// preferred one. A type can only be turned on when it works: a verified
// software token, a verified phone number.
func applyMFAPreference(u *user, sms, tot *mfaSettings) error {
	if sms != nil && sms.PreferredMfa && tot != nil && tot.PreferredMfa {
		return invalidParam("Only one MFA type can be preferred.")
	}
	if tot != nil {
		if tot.Enabled && (!u.TOTPVerified || len(u.TOTPSecret) == 0) {
			return invalidParam("User does not have delivery config set to turn on SOFTWARE_TOKEN_MFA")
		}
		u.TOTPEnabled = tot.Enabled
	}
	if sms != nil {
		if sms.Enabled && !(u.Attrs["phone_number"] != "" && u.verified("phone_number")) {
			return invalidParam("User does not have delivery config set to turn on SMS_MFA")
		}
		u.SMSEnabled = sms.Enabled
	}
	switch {
	case sms != nil && sms.Enabled && sms.PreferredMfa:
		u.PreferredMFA = chSMS
	case tot != nil && tot.Enabled && tot.PreferredMfa:
		u.PreferredMFA = chTOTP
	}
	switch {
	case u.PreferredMFA == chSMS && !u.SMSEnabled, u.PreferredMFA == chTOTP && !u.TOTPEnabled:
		u.PreferredMFA = ""
	}
	if u.PreferredMFA == "" {
		switch {
		case u.SMSEnabled && !u.TOTPEnabled:
			u.PreferredMFA = chSMS
		case u.TOTPEnabled && !u.SMSEnabled:
			u.PreferredMFA = chTOTP
		}
	}
	return nil
}

func (s *Service) setUserMFAPreference(ctx context.Context, in *setMFAPreferenceInput) (*struct{}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, t.sc, t.p, t.u.Username, func(u *user) error {
		return applyMFAPreference(u, in.SMSMfaSettings, in.SoftwareTokenMfaSettings)
	})
	return &struct{}{}, err
}

func (s *Service) adminSetUserMFAPreference(ctx context.Context, in *setMFAPreferenceInput) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, sc, p, u.Username, func(u *user) error {
		return applyMFAPreference(u, in.SMSMfaSettings, in.SoftwareTokenMfaSettings)
	})
	return &struct{}{}, err
}

func (s *Service) registerMFA() {
	protocol.Register(s.table, "AssociateSoftwareToken", s.associateSoftwareToken)
	protocol.Register(s.table, "VerifySoftwareToken", s.verifySoftwareToken)
	protocol.Register(s.table, "SetUserMFAPreference", s.setUserMFAPreference)
	protocol.Register(s.table, "AdminSetUserMFAPreference", s.adminSetUserMFAPreference)
}
