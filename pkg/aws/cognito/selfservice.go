package cognito

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type signUpInput struct {
	ClientId       string            `json:"ClientId"`
	SecretHash     string            `json:"SecretHash"`
	Username       string            `json:"Username"`
	Password       string            `json:"Password"`
	UserAttributes []attributeType   `json:"UserAttributes"`
	ValidationData []attributeType   `json:"ValidationData"`
	ClientMetadata map[string]string `json:"ClientMetadata"`
}

type signUpOutput struct {
	UserConfirmed       bool                 `json:"UserConfirmed"`
	UserSub             string               `json:"UserSub"`
	CodeDeliveryDetails *codeDeliveryDetails `json:"CodeDeliveryDetails,omitempty"`
}

func (s *Service) signUp(ctx context.Context, in *signUpInput) (*signUpOutput, error) {
	sc, p, c, err := s.findClient(ctx, in.ClientId)
	if err != nil {
		return nil, err
	}
	if err := checkSecretHash(c, in.Username, in.SecretHash); err != nil {
		return nil, err
	}
	if cfg := p.Pool.AdminCreateUserConfig; cfg != nil && cfg.AllowAdminCreateUserOnly {
		return nil, notAuthorized("SignUp is not permitted for this user pool")
	}
	attrs := attrMap(in.UserAttributes)
	delete(attrs, "email_verified")
	delete(attrs, "phone_number_verified")
	if len(c.WriteAttributes) > 0 {
		for name := range attrs {
			if !slices.Contains(c.WriteAttributes, name) {
				return nil, notAuthorized("A client attempted to write unauthorized attribute")
			}
		}
	}
	if err := p.resolveNewUsername(in.Username, attrs); err != nil {
		return nil, err
	}
	if err := p.checkAttrs(attrs, nil, true); err != nil {
		return nil, err
	}
	if err := checkContact(attrs); err != nil {
		return nil, err
	}
	if msg := checkPassword(p.policy(), in.Password); msg != "" {
		return nil, invalidPassword(msg)
	}
	if err := s.rejectCompromised(ctx, sc, p, c.ClientId, "SIGN_UP", in.Password); err != nil {
		return nil, err
	}
	if old, err := s.findUser(ctx, sc, p, in.Username); err != nil {
		return nil, err
	} else if old != nil {
		return nil, fail("UsernameExistsException", "User already exists")
	}
	u := s.newUser(p, in.Username, attrs, statusUnconfirmed)
	s.setPassword(p, u, in.Password)

	ev := s.event(p, c.ClientId, "PreSignUp_SignUp", u.Username, object{"userAttributes": userAttrs(u),
		"validationData": attrMapAny(in.ValidationData), "clientMetadata": in.ClientMetadata})
	resp, _, err := s.trigger(ctx, p, "PreSignUp", ev)
	if err != nil {
		return nil, err
	}
	autoConfirm := boolOf(resp["autoConfirmUser"])
	if boolOf(resp["autoVerifyEmail"]) && u.Attrs["email"] != "" {
		u.Attrs["email_verified"] = "true"
	}
	if boolOf(resp["autoVerifyPhone"]) && u.Attrs["phone_number"] != "" {
		u.Attrs["phone_number_verified"] = "true"
	}
	out := &signUpOutput{UserSub: u.sub()}
	if autoConfirm {
		u.Status, out.UserConfirmed = statusConfirmed, true
	} else if to, ok := s.verificationTarget(p, u); ok {
		code := s.newCode(u, codeConfirm, to.attr, confirmCodeLife)
		if err := s.send(ctx, sc, p, c.ClientId, u, to, purposeSignUp, code, in.ClientMetadata); err != nil {
			return nil, err
		}
		out.CodeDeliveryDetails = to.details()
	}
	if err := s.saveUser(ctx, sc, p, u); err != nil {
		return nil, err
	}
	if autoConfirm {
		if err := s.postConfirmation(ctx, p, c, u, "PostConfirmation_ConfirmSignUp", in.ClientMetadata); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func attrMapAny(list []attributeType) object {
	out := object{}
	for _, a := range list {
		out[a.Name] = a.Value
	}
	return out
}

// verificationTarget is where a new user's confirmation code goes: the first
// of the pool's auto-verified attributes the user has.
func (s *Service) verificationTarget(p *poolRecord, u *user) (recipient, bool) {
	for _, attr := range []string{"email", "phone_number"} {
		if p.autoVerifies(attr) && u.Attrs[attr] != "" {
			return recipientFor(attr, u.Attrs[attr]), true
		}
	}
	return recipient{}, false
}

func (s *Service) postConfirmation(ctx context.Context, p *poolRecord, c *userPoolClient, u *user, source string, meta map[string]string) error {
	ev := s.event(p, c.ClientId, source, u.Username, object{"userAttributes": userAttrs(u), "clientMetadata": meta})
	_, _, err := s.trigger(ctx, p, "PostConfirmation", ev)
	return err
}

type confirmSignUpInput struct {
	ClientId           string            `json:"ClientId"`
	Username           string            `json:"Username"`
	ConfirmationCode   string            `json:"ConfirmationCode"`
	SecretHash         string            `json:"SecretHash"`
	ForceAliasCreation bool              `json:"ForceAliasCreation"`
	ClientMetadata     map[string]string `json:"ClientMetadata"`
}

// userForCode finds the user a code call is about. When the client hides
// whether users exist, an unknown user looks like a wrong code.
func (s *Service) userForCode(ctx context.Context, sc scope, p *poolRecord, c *userPoolClient, name string) (*user, error) {
	u, err := s.findUser(ctx, sc, p, name)
	if err != nil {
		return nil, err
	}
	if u == nil {
		if c.preventExistence() {
			return nil, fail("CodeMismatchException", "Invalid verification code provided, please try again.")
		}
		return nil, userNotFound()
	}
	return u, nil
}

func (s *Service) confirmSignUp(ctx context.Context, in *confirmSignUpInput) (*struct{}, error) {
	sc, p, c, err := s.findClient(ctx, in.ClientId)
	if err != nil {
		return nil, err
	}
	if err := checkSecretHash(c, in.Username, in.SecretHash); err != nil {
		return nil, err
	}
	u, err := s.userForCode(ctx, sc, p, c, in.Username)
	if err != nil {
		return nil, err
	}
	u, err = s.updateUser(ctx, sc, p, u.Username, func(u *user) error {
		if u.Status != statusUnconfirmed {
			return notAuthorized("User cannot be confirmed. Current status is %s", u.Status)
		}
		attr, err := s.checkCode(u, codeConfirm, in.ConfirmationCode)
		if err != nil {
			return err
		}
		u.Status = statusConfirmed
		if attr != "" {
			u.Attrs[attr+"_verified"] = "true"
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &struct{}{}, s.postConfirmation(ctx, p, c, u, "PostConfirmation_ConfirmSignUp", in.ClientMetadata)
}

type resendInput struct {
	ClientId       string            `json:"ClientId"`
	Username       string            `json:"Username"`
	SecretHash     string            `json:"SecretHash"`
	ClientMetadata map[string]string `json:"ClientMetadata"`
}

type codeDeliveryOutput struct {
	CodeDeliveryDetails *codeDeliveryDetails `json:"CodeDeliveryDetails,omitempty"`
}

func (s *Service) resendConfirmationCode(ctx context.Context, in *resendInput) (*codeDeliveryOutput, error) {
	sc, p, c, err := s.findClient(ctx, in.ClientId)
	if err != nil {
		return nil, err
	}
	if err := checkSecretHash(c, in.Username, in.SecretHash); err != nil {
		return nil, err
	}
	u, err := s.findUser(ctx, sc, p, in.Username)
	if err != nil {
		return nil, err
	}
	if u == nil {
		if c.preventExistence() {
			return &codeDeliveryOutput{fakeDelivery()}, nil
		}
		return nil, userNotFound()
	}
	if u.Status != statusUnconfirmed {
		return nil, invalidParam("User is already confirmed.")
	}
	to, ok := s.verificationTarget(p, u)
	if !ok {
		return nil, invalidParam("Cannot resend codes. Auto verification not turned on.")
	}
	code := s.code()
	if err := s.send(ctx, sc, p, c.ClientId, u, to, purposeResend, code, in.ClientMetadata); err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, sc, p, u.Username, func(u *user) error {
		u.Codes = nil
		s.newCodeWith(u, codeConfirm, to.attr, code, confirmCodeLife)
		return nil
	})
	return &codeDeliveryOutput{to.details()}, err
}

// newCodeWith keeps a code that has already been made and sent.
func (s *Service) newCodeWith(u *user, kind, attr, code string, life time.Duration) {
	if u.Codes == nil {
		u.Codes = map[string]codeRecord{}
	}
	u.Codes[kind] = codeRecord{Code: code, Expires: s.now().Add(life).UnixMilli(), Attr: attr}
}

// fakeDelivery is what a client that hides whether users exist is told when
// the user doesn't exist.
func fakeDelivery() *codeDeliveryDetails {
	return &codeDeliveryDetails{Destination: "u***@e***.com", DeliveryMedium: "EMAIL", AttributeName: "email"}
}

// recoveryTarget picks where a password reset code goes, by the pool's
// AccountRecoverySetting priorities.
func recoveryTarget(p *poolRecord, u *user) (recipient, error) {
	mechs := slices.Clone(p.Pool.AccountRecoverySetting.RecoveryMechanisms)
	sort.SliceStable(mechs, func(i, j int) bool { return mechs[i].Priority < mechs[j].Priority })
	for _, m := range mechs {
		switch m.Name {
		case "verified_email":
			if u.verified("email") && u.Attrs["email"] != "" {
				return recipientFor("email", u.Attrs["email"]), nil
			}
		case "verified_phone_number":
			if u.verified("phone_number") && u.Attrs["phone_number"] != "" {
				return recipientFor("phone_number", u.Attrs["phone_number"]), nil
			}
		case "admin_only":
			return recipient{}, notAuthorized("User password cannot be reset in the current state.")
		}
	}
	return recipient{}, invalidParam("Cannot reset password for the user as there is no registered/verified email or phone_number")
}

func (s *Service) forgotPassword(ctx context.Context, in *resendInput) (*codeDeliveryOutput, error) {
	sc, p, c, err := s.findClient(ctx, in.ClientId)
	if err != nil {
		return nil, err
	}
	if err := checkSecretHash(c, in.Username, in.SecretHash); err != nil {
		return nil, err
	}
	u, err := s.findUser(ctx, sc, p, in.Username)
	if err != nil {
		return nil, err
	}
	if u == nil {
		st := &authState{sc: sc, p: p, c: c, meta: in.ClientMetadata}
		if u, err = s.migrate(ctx, st, in.Username, "", "UserMigration_ForgotPassword"); err != nil {
			return nil, err
		}
	}
	if u == nil {
		if c.preventExistence() {
			return &codeDeliveryOutput{fakeDelivery()}, nil
		}
		return nil, userNotFound()
	}
	if u.Disabled {
		return nil, notAuthorized("User is disabled.")
	}
	if u.Status == statusForce {
		return nil, notAuthorized("User password cannot be reset in the current state.")
	}
	to, err := recoveryTarget(p, u)
	if err != nil {
		return nil, err
	}
	return s.sendReset(ctx, sc, p, c.ClientId, u, to, purposeForgotPassword, in.ClientMetadata)
}

// sendReset sends a password reset code and keeps it on the user.
func (s *Service) sendReset(ctx context.Context, sc scope, p *poolRecord, clientID string, u *user, to recipient, purpose string, meta map[string]string) (*codeDeliveryOutput, error) {
	code := s.code()
	if err := s.send(ctx, sc, p, clientID, u, to, purpose, code, meta); err != nil {
		return nil, err
	}
	_, err := s.updateUser(ctx, sc, p, u.Username, func(u *user) error {
		s.newCodeWith(u, codeReset, to.attr, code, resetCodeLife)
		return nil
	})
	return &codeDeliveryOutput{to.details()}, err
}

type confirmForgotInput struct {
	ClientId         string            `json:"ClientId"`
	Username         string            `json:"Username"`
	ConfirmationCode string            `json:"ConfirmationCode"`
	Password         string            `json:"Password"`
	SecretHash       string            `json:"SecretHash"`
	ClientMetadata   map[string]string `json:"ClientMetadata"`
}

func (s *Service) confirmForgotPassword(ctx context.Context, in *confirmForgotInput) (*struct{}, error) {
	sc, p, c, err := s.findClient(ctx, in.ClientId)
	if err != nil {
		return nil, err
	}
	if err := checkSecretHash(c, in.Username, in.SecretHash); err != nil {
		return nil, err
	}
	u, err := s.userForCode(ctx, sc, p, c, in.Username)
	if err != nil {
		return nil, err
	}
	if msg := checkPassword(p.policy(), in.Password); msg != "" {
		return nil, invalidPassword(msg)
	}
	if err := s.rejectCompromised(ctx, sc, p, c.ClientId, "PASSWORD_CHANGE", in.Password); err != nil {
		return nil, err
	}
	u, err = s.updateUser(ctx, sc, p, u.Username, func(u *user) error {
		attr, err := s.checkCode(u, codeReset, in.ConfirmationCode)
		if err != nil {
			return err
		}
		if err := checkPasswordHistory(p, u, in.Password); err != nil {
			return err
		}
		s.setPassword(p, u, in.Password)
		if u.Status == statusReset || u.Status == statusUnconfirmed && attr != "" {
			u.Status = statusConfirmed
		}
		if attr != "" {
			u.Attrs[attr+"_verified"] = "true"
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &struct{}{}, s.postConfirmation(ctx, p, c, u, "PostConfirmation_ConfirmForgotPassword", in.ClientMetadata)
}

type changePasswordInput struct {
	AccessToken      string `json:"AccessToken"`
	PreviousPassword string `json:"PreviousPassword"`
	ProposedPassword string `json:"ProposedPassword"`
}

func (s *Service) changePassword(ctx context.Context, in *changePasswordInput) (*struct{}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	if msg := checkPassword(t.p.policy(), in.ProposedPassword); msg != "" {
		return nil, invalidPassword(msg)
	}
	clientID, _ := t.claims["client_id"].(string)
	if err := s.rejectCompromised(ctx, t.sc, t.p, clientID, "PASSWORD_CHANGE", in.ProposedPassword); err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, t.sc, t.p, t.u.Username, func(u *user) error {
		if !u.passwordMatches(in.PreviousPassword) {
			return wrongPassword()
		}
		if err := checkPasswordHistory(t.p, u, in.ProposedPassword); err != nil {
			return err
		}
		s.setPassword(t.p, u, in.ProposedPassword)
		return nil
	})
	return &struct{}{}, err
}

type accessTokenInput struct {
	AccessToken string `json:"AccessToken"`
}

type getUserOutput struct {
	Username            string          `json:"Username"`
	UserAttributes      []attributeType `json:"UserAttributes"`
	MFAOptions          []mfaOption     `json:"MFAOptions,omitempty"`
	PreferredMfaSetting string          `json:"PreferredMfaSetting,omitempty"`
	UserMFASettingList  []string        `json:"UserMFASettingList,omitempty"`
}

func (s *Service) getUser(ctx context.Context, in *accessTokenInput) (*getUserOutput, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	list, preferred := t.u.mfaSettings()
	return &getUserOutput{Username: t.u.Username, UserAttributes: attrList(t.u.Attrs, nil),
		PreferredMfaSetting: preferred, UserMFASettingList: list}, nil
}

type updateAttributesInput struct {
	AccessToken    string            `json:"AccessToken"`
	UserAttributes []attributeType   `json:"UserAttributes"`
	ClientMetadata map[string]string `json:"ClientMetadata"`
}

type updateAttributesOutput struct {
	CodeDeliveryDetailsList []*codeDeliveryDetails `json:"CodeDeliveryDetailsList,omitempty"`
}

func (s *Service) updateUserAttributes(ctx context.Context, in *updateAttributesInput) (*updateAttributesOutput, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	set := attrMap(in.UserAttributes)
	delete(set, "email_verified")
	delete(set, "phone_number_verified")
	if len(set) == 0 {
		return nil, invalidParam("At least one attribute to update is required.")
	}
	if cid, _ := t.claims["client_id"].(string); cid != "" {
		if c, err := getObj[userPoolClient](ctx, t.sc.db, t.p.Pool.Id, "client", cid); err == nil && c != nil && len(c.WriteAttributes) > 0 {
			for name := range set {
				if !slices.Contains(c.WriteAttributes, name) {
					return nil, notAuthorized("A client attempted to write unauthorized attribute")
				}
			}
		}
	}
	clientID, _ := t.claims["client_id"].(string)
	return s.setAttributes(ctx, t.sc, t.p, clientID, t.u, set, in.ClientMetadata, false)
}

// setAttributes changes a user's attributes. An email or phone number that
// changes stops being verified, and when the pool auto-verifies it, a code
// goes to the new value. admin lets the caller set the *_verified flags.
func (s *Service) setAttributes(ctx context.Context, sc scope, p *poolRecord, clientID string, u *user, set map[string]string, meta map[string]string, admin bool) (*updateAttributesOutput, error) {
	if err := p.checkAttrs(set, u.Attrs, false); err != nil {
		return nil, err
	}
	if err := checkContact(set); err != nil {
		return nil, err
	}
	var settings struct{ AttributesRequireVerificationBeforeUpdate []string }
	json.Unmarshal(p.Pool.UserAttributeUpdateSettings, &settings)
	pending := func(attr string) bool {
		return set[attr] != "" && slices.Contains(settings.AttributesRequireVerificationBeforeUpdate, attr) && !(admin && set[attr+"_verified"] == "true")
	}
	var sends []recipient
	var codes []string
	for _, attr := range []string{"email", "phone_number"} {
		v, ok := set[attr]
		if !ok || u.Attrs[attr] == v {
			continue
		}
		if pending(attr) || !admin && p.autoVerifies(attr) && v != "" {
			sends = append(sends, recipientFor(attr, v))
		}
	}
	out := &updateAttributesOutput{}
	preview := *u
	preview.Attrs = map[string]string{}
	for k, val := range u.Attrs {
		preview.Attrs[k] = val
	}
	for k, val := range set {
		preview.Attrs[k] = val
	}
	for _, to := range sends {
		code := s.code()
		if err := s.send(ctx, sc, p, clientID, &preview, to, purposeUpdateAttribute, code, meta); err != nil {
			return nil, err
		}
		codes = append(codes, code)
		out.CodeDeliveryDetailsList = append(out.CodeDeliveryDetailsList, to.details())
	}
	_, err := s.updateUser(ctx, sc, p, u.Username, func(current *user) error {
		for _, attr := range []string{"email", "phone_number"} {
			_, valueSet := set[attr]
			_, verifiedSet := set[attr+"_verified"]
			if (valueSet || verifiedSet) && (current.Attrs[attr] != u.Attrs[attr] || current.PendingAttributes[attr] != u.PendingAttributes[attr]) {
				return invalidParam("The contact attribute changed. Submit the update again.")
			}
		}
		u := current
		for k, v := range set {
			if (k == "email_verified" || k == "phone_number_verified") && pending(strings.TrimSuffix(k, "_verified")) {
				continue
			}
			if k == "email" || k == "phone_number" {
				delete(u.PendingAttributes, k)
				delete(u.Codes, codeAttr+k)
				if u.Attrs[k] == v {
					continue
				}
				if pending(k) {
					if u.PendingAttributes == nil {
						u.PendingAttributes = map[string]string{}
					}
					u.PendingAttributes[k] = v
					continue
				}
			}
			if v == "" {
				delete(u.Attrs, k)
			} else {
				u.Attrs[k] = v
			}
			if (k == "email" || k == "phone_number") && !(admin && set[k+"_verified"] != "") {
				u.Attrs[k+"_verified"] = "false"
			}
		}
		for i, to := range sends {
			if u.PendingAttributes[to.attr] != "" || u.Attrs[to.attr] == set[to.attr] {
				s.newCodeWith(u, codeAttr+to.attr, to.attr, codes[i], confirmCodeLife)
			}
		}
		return nil
	})
	return out, err
}

type deleteAttributesInput struct {
	AccessToken        string   `json:"AccessToken"`
	UserAttributeNames []string `json:"UserAttributeNames"`
}

func (s *Service) deleteUserAttributes(ctx context.Context, in *deleteAttributesInput) (*struct{}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	return &struct{}{}, s.removeAttributes(ctx, t.sc, t.p, t.u, in.UserAttributeNames)
}

func (s *Service) removeAttributes(ctx context.Context, sc scope, p *poolRecord, u *user, names []string) error {
	for _, n := range names {
		sa := p.schemaFor(n)
		if sa == nil {
			return invalidParam("Invalid user attributes: Attribute does not exist in the schema: %s", n)
		}
		if n == "sub" || sa.Mutable != nil && !*sa.Mutable || sa.Required != nil && *sa.Required {
			return invalidParam("Cannot delete the attribute %s.", n)
		}
	}
	_, err := s.updateUser(ctx, sc, p, u.Username, func(u *user) error {
		for _, n := range names {
			delete(u.Attrs, n)
			if n == "email" || n == "phone_number" {
				delete(u.Attrs, n+"_verified")
				delete(u.PendingAttributes, n)
				delete(u.Codes, codeAttr+n)
			}
		}
		return nil
	})
	return err
}

type attributeCodeInput struct {
	AccessToken    string            `json:"AccessToken"`
	AttributeName  string            `json:"AttributeName"`
	Code           string            `json:"Code"`
	ClientMetadata map[string]string `json:"ClientMetadata"`
}

func (s *Service) getUserAttributeVerificationCode(ctx context.Context, in *attributeCodeInput) (*codeDeliveryOutput, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	if in.AttributeName != "email" && in.AttributeName != "phone_number" {
		return nil, invalidParam("Verification is only supported for the email and phone_number attributes.")
	}
	to, ok := pickRecipient(t.u, in.AttributeName)
	if pending := t.u.PendingAttributes[in.AttributeName]; pending != "" {
		to, ok = recipientFor(in.AttributeName, pending), true
	}
	if !ok {
		return nil, invalidParam("User has no %s to verify.", in.AttributeName)
	}
	code := s.code()
	clientID, _ := t.claims["client_id"].(string)
	if err := s.send(ctx, t.sc, t.p, clientID, t.u, to, purposeVerifyAttribute, code, in.ClientMetadata); err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, t.sc, t.p, t.u.Username, func(u *user) error {
		if firstOf(u.PendingAttributes[in.AttributeName], u.Attrs[in.AttributeName]) != firstOf(t.u.PendingAttributes[in.AttributeName], t.u.Attrs[in.AttributeName]) {
			return invalidParam("Attribute changed. Request a new verification code.")
		}
		s.newCodeWith(u, codeAttr+in.AttributeName, in.AttributeName, code, confirmCodeLife)
		return nil
	})
	return &codeDeliveryOutput{to.details()}, err
}

func (s *Service) verifyUserAttribute(ctx context.Context, in *attributeCodeInput) (*struct{}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, t.sc, t.p, t.u.Username, func(u *user) error {
		if _, err := s.checkCode(u, codeAttr+in.AttributeName, in.Code); err != nil {
			return err
		}
		if v := u.PendingAttributes[in.AttributeName]; v != "" {
			if slices.Contains(t.p.Pool.AliasAttributes, in.AttributeName) || slices.Contains(t.p.Pool.UsernameAttributes, in.AttributeName) {
				other, err := s.findUser(ctx, t.sc, t.p, v)
				if err != nil {
					return err
				}
				if other != nil && other.Username != u.Username {
					return fail("AliasExistsException", "An account with the given %s already exists.", in.AttributeName)
				}
			}
			u.Attrs[in.AttributeName] = v
			delete(u.PendingAttributes, in.AttributeName)
		}
		u.Attrs[in.AttributeName+"_verified"] = "true"
		return nil
	})
	return &struct{}{}, err
}

func (s *Service) deleteUser(ctx context.Context, in *accessTokenInput) (*struct{}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	return &struct{}{}, s.removeUser(ctx, t.sc, t.p, t.u)
}

func (s *Service) removeUser(ctx context.Context, sc scope, p *poolRecord, u *user) error {
	if _, err := sc.db.ExecContext(ctx, `DELETE FROM cognito_users WHERE pool_id = ? AND username = ?`, p.Pool.Id, p.ukey(u.Username)); err != nil {
		return err
	}
	if _, err := sc.db.ExecContext(ctx, `DELETE FROM cognito_members WHERE pool_id = ? AND username = ?`, p.Pool.Id, u.Username); err != nil {
		return err
	}
	_, err := sc.db.ExecContext(ctx, `DELETE FROM cognito_tokens WHERE pool_id = ? AND username = ?`, p.Pool.Id, u.Username)
	return err
}

func (s *Service) globalSignOut(ctx context.Context, in *accessTokenInput) (*struct{}, error) {
	t, err := s.authenticate(ctx, in.AccessToken)
	if err != nil {
		return nil, err
	}
	return &struct{}{}, s.revokeUserTokens(ctx, t.sc, t.p.Pool.Id, t.u.Username)
}

type revokeTokenInput struct {
	Token        string `json:"Token"`
	ClientId     string `json:"ClientId"`
	ClientSecret string `json:"ClientSecret"`
}

func (s *Service) revokeToken(ctx context.Context, in *revokeTokenInput) (*struct{}, error) {
	sc, _, c, err := s.findClient(ctx, in.ClientId)
	if err != nil {
		return nil, err
	}
	if c.ClientSecret != "" && in.ClientSecret != c.ClientSecret {
		return nil, notAuthorized("Unable to verify secret hash for client %s", c.ClientId)
	}
	if c.EnableTokenRevocation != nil && !*c.EnableTokenRevocation {
		return nil, fail("UnsupportedTokenTypeException", "Token revocation is not enabled for this client.")
	}
	r, err := s.loadRefresh(ctx, sc, in.Token)
	if err != nil {
		return nil, err
	}
	if r == nil || r.client != c.ClientId {
		return &struct{}{}, nil
	}
	// A refresh token and the access tokens issued with it share an origin.
	_, err = sc.db.ExecContext(ctx, `UPDATE cognito_tokens SET revoked = 1 WHERE origin_jti = ?`, r.origin)
	return &struct{}{}, err
}

func (s *Service) registerUsers() {
	protocol.Register(s.table, "SignUp", s.signUp)
	protocol.Register(s.table, "ConfirmSignUp", s.confirmSignUp)
	protocol.Register(s.table, "ResendConfirmationCode", s.resendConfirmationCode)
	protocol.Register(s.table, "ForgotPassword", s.forgotPassword)
	protocol.Register(s.table, "ConfirmForgotPassword", s.confirmForgotPassword)
	protocol.Register(s.table, "ChangePassword", s.changePassword)
	protocol.Register(s.table, "GetUser", s.getUser)
	protocol.Register(s.table, "UpdateUserAttributes", s.updateUserAttributes)
	protocol.Register(s.table, "DeleteUserAttributes", s.deleteUserAttributes)
	protocol.Register(s.table, "GetUserAttributeVerificationCode", s.getUserAttributeVerificationCode)
	protocol.Register(s.table, "VerifyUserAttribute", s.verifyUserAttribute)
	protocol.Register(s.table, "DeleteUser", s.deleteUser)
	protocol.Register(s.table, "GlobalSignOut", s.globalSignOut)
	protocol.Register(s.table, "RevokeToken", s.revokeToken)
}
