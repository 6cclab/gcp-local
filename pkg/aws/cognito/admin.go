package cognito

import (
	"context"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type adminCreateUserInput struct {
	UserPoolId             string            `json:"UserPoolId"`
	Username               string            `json:"Username"`
	UserAttributes         []attributeType   `json:"UserAttributes"`
	ValidationData         []attributeType   `json:"ValidationData"`
	TemporaryPassword      string            `json:"TemporaryPassword"`
	ForceAliasCreation     bool              `json:"ForceAliasCreation"`
	MessageAction          string            `json:"MessageAction"`
	DesiredDeliveryMediums []string          `json:"DesiredDeliveryMediums"`
	ClientMetadata         map[string]string `json:"ClientMetadata"`
}

type userOutput struct {
	User *userType `json:"User"`
}

// tempPassword makes a password that passes the pool's policy.
func (s *Service) tempPassword(p *poolRecord) string {
	pol := p.policy()
	const lower, upper, digits = "abcdefghijkmnopqrstuvwxyz", "ABCDEFGHJKLMNPQRSTUVWXYZ", "23456789"
	const sym = "!@#$%^&*"
	for {
		pw := s.randString(lower, 3) + s.randString(upper, 3) + s.randString(digits, 3) + s.randString(sym, 1)
		for len(pw) < max(pol.MinimumLength, 10) {
			pw += s.randString(lower+upper+digits, 1)
		}
		if checkPassword(pol, pw) == "" {
			return pw
		}
		if !on(pol.RequireSymbols) || !on(pol.RequireNumbers) || !on(pol.RequireUppercase) || !on(pol.RequireLowercase) {
			return pw
		}
	}
}

func (s *Service) adminCreateUser(ctx context.Context, in *adminCreateUserInput) (*userOutput, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	switch in.MessageAction {
	case "", "RESEND", "SUPPRESS":
	default:
		return nil, invalidParam("1 validation error detected: Value '%s' at 'messageAction' failed to satisfy constraint: Member must satisfy enum value set: [RESEND, SUPPRESS]", in.MessageAction)
	}
	existing, err := s.findUser(ctx, sc, p, in.Username)
	if err != nil {
		return nil, err
	}
	if in.MessageAction == "RESEND" {
		return s.resendInvite(ctx, sc, p, existing, in)
	}
	if existing != nil {
		return nil, fail("UsernameExistsException", "User account already exists")
	}
	attrs := attrMap(in.UserAttributes)
	if err := p.resolveNewUsername(in.Username, attrs); err != nil {
		return nil, err
	}
	if err := p.checkAttrs(attrs, nil, true); err != nil {
		return nil, err
	}
	if err := checkContact(attrs); err != nil {
		return nil, err
	}
	password := in.TemporaryPassword
	if password == "" {
		password = s.tempPassword(p)
	} else if msg := checkPassword(p.policy(), password); msg != "" {
		return nil, invalidPassword(msg)
	}
	u := s.newUser(p, in.Username, attrs, statusForce)
	s.setPassword(p, u, password)
	ev := s.event(p, "", "PreSignUp_AdminCreateUser", u.Username, object{"userAttributes": userAttrs(u),
		"validationData": attrMapAny(in.ValidationData), "clientMetadata": in.ClientMetadata})
	if _, _, err := s.trigger(ctx, p, "PreSignUp", ev); err != nil {
		return nil, err
	}
	if in.MessageAction != "SUPPRESS" {
		if err := s.invite(ctx, sc, p, u, password, in.DesiredDeliveryMediums, in.ClientMetadata); err != nil {
			return nil, err
		}
	}
	if err := s.saveUser(ctx, sc, p, u); err != nil {
		return nil, err
	}
	t := u.userType(nil)
	return &userOutput{&t}, nil
}

// invite sends an admin-created user their temporary password: by the first
// of the requested media the user can be reached by, else by email, else by
// SMS. Without an email address or phone number there is nobody to tell.
func (s *Service) invite(ctx context.Context, sc scope, p *poolRecord, u *user, password string, mediums []string, meta map[string]string) error {
	if len(mediums) == 0 {
		mediums = []string{"SMS"}
	}
	var to recipient
	var ok bool
	for _, m := range mediums {
		attr := map[string]string{"EMAIL": "email", "SMS": "phone_number"}[m]
		if to, ok = pickRecipient(u, attr); ok && attr != "" {
			break
		}
		ok = false
	}
	if !ok {
		to, ok = pickRecipient(u, "")
	}
	if !ok {
		return nil
	}
	return s.send(ctx, sc, p, "", u, to, purposeAdminCreate, password, meta)
}

// resendInvite answers AdminCreateUser's RESEND: a new temporary password,
// since the old one is stored only as a hash.
func (s *Service) resendInvite(ctx context.Context, sc scope, p *poolRecord, u *user, in *adminCreateUserInput) (*userOutput, error) {
	if u == nil {
		return nil, userNotFound()
	}
	if u.Status != statusForce {
		return nil, fail("UnsupportedUserStateException", "User is not in the FORCE_CHANGE_PASSWORD state.")
	}
	password := firstOf(in.TemporaryPassword, s.tempPassword(p))
	if err := s.invite(ctx, sc, p, u, password, in.DesiredDeliveryMediums, in.ClientMetadata); err != nil {
		return nil, err
	}
	u, err := s.updateUser(ctx, sc, p, u.Username, func(u *user) error {
		s.setPassword(p, u, password)
		return nil
	})
	if err != nil {
		return nil, err
	}
	t := u.userType(nil)
	return &userOutput{&t}, nil
}

type adminUserInput struct {
	UserPoolId     string            `json:"UserPoolId"`
	Username       string            `json:"Username"`
	ClientMetadata map[string]string `json:"ClientMetadata"`
}

// adminUser finds a user an admin call names.
func (s *Service) adminUser(ctx context.Context, poolID, username string) (scope, *poolRecord, *user, error) {
	sc, p, err := s.pool(ctx, poolID)
	if err != nil {
		return sc, nil, nil, err
	}
	u, err := s.requireUser(ctx, sc, p, username)
	return sc, p, u, err
}

type adminGetUserOutput struct {
	Username             string          `json:"Username"`
	UserAttributes       []attributeType `json:"UserAttributes"`
	UserCreateDate       protocol.Time   `json:"UserCreateDate"`
	UserLastModifiedDate protocol.Time   `json:"UserLastModifiedDate"`
	Enabled              bool            `json:"Enabled"`
	UserStatus           string          `json:"UserStatus"`
	MFAOptions           []mfaOption     `json:"MFAOptions,omitempty"`
	PreferredMfaSetting  string          `json:"PreferredMfaSetting,omitempty"`
	UserMFASettingList   []string        `json:"UserMFASettingList,omitempty"`
}

func (s *Service) adminGetUser(ctx context.Context, in *adminUserInput) (*adminGetUserOutput, error) {
	_, _, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	t := u.userType(nil)
	list, preferred := u.mfaSettings()
	return &adminGetUserOutput{Username: u.Username, UserAttributes: t.Attributes, UserCreateDate: t.UserCreateDate,
		UserLastModifiedDate: t.UserLastModifiedDate, Enabled: t.Enabled, UserStatus: t.UserStatus,
		PreferredMfaSetting: preferred, UserMFASettingList: list}, nil
}

func (s *Service) adminDeleteUser(ctx context.Context, in *adminUserInput) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	return &struct{}{}, s.removeUser(ctx, sc, p, u)
}

func (s *Service) adminConfirmSignUp(ctx context.Context, in *adminUserInput) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	u, err = s.updateUser(ctx, sc, p, u.Username, func(u *user) error {
		if u.Status != statusUnconfirmed {
			return notAuthorized("User cannot be confirmed. Current status is %s", u.Status)
		}
		u.Status = statusConfirmed
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &struct{}{}, s.postConfirmation(ctx, p, &userPoolClient{}, u, "PostConfirmation_ConfirmSignUp", in.ClientMetadata)
}

type adminSetPasswordInput struct {
	UserPoolId string `json:"UserPoolId"`
	Username   string `json:"Username"`
	Password   string `json:"Password"`
	Permanent  bool   `json:"Permanent"`
}

func (s *Service) adminSetUserPassword(ctx context.Context, in *adminSetPasswordInput) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	if msg := checkPassword(p.policy(), in.Password); msg != "" {
		return nil, invalidPassword(msg)
	}
	_, err = s.updateUser(ctx, sc, p, u.Username, func(u *user) error {
		if err := checkPasswordHistory(p, u, in.Password); err != nil {
			return err
		}
		s.setPassword(p, u, in.Password)
		if in.Permanent {
			u.Status = statusConfirmed
		} else {
			u.Status = statusForce
		}
		return nil
	})
	return &struct{}{}, err
}

type adminUpdateAttributesInput struct {
	UserPoolId     string            `json:"UserPoolId"`
	Username       string            `json:"Username"`
	UserAttributes []attributeType   `json:"UserAttributes"`
	ClientMetadata map[string]string `json:"ClientMetadata"`
}

func (s *Service) adminUpdateUserAttributes(ctx context.Context, in *adminUpdateAttributesInput) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	_, err = s.setAttributes(ctx, sc, p, "", u, attrMap(in.UserAttributes), in.ClientMetadata, true)
	return &struct{}{}, err
}

type adminDeleteAttributesInput struct {
	UserPoolId         string   `json:"UserPoolId"`
	Username           string   `json:"Username"`
	UserAttributeNames []string `json:"UserAttributeNames"`
}

func (s *Service) adminDeleteUserAttributes(ctx context.Context, in *adminDeleteAttributesInput) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	return &struct{}{}, s.removeAttributes(ctx, sc, p, u, in.UserAttributeNames)
}

func (s *Service) setEnabled(ctx context.Context, in *adminUserInput, enabled bool) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, sc, p, u.Username, func(u *user) error { u.Disabled = !enabled; return nil })
	return &struct{}{}, err
}

func (s *Service) adminDisableUser(ctx context.Context, in *adminUserInput) (*struct{}, error) {
	return s.setEnabled(ctx, in, false)
}

func (s *Service) adminEnableUser(ctx context.Context, in *adminUserInput) (*struct{}, error) {
	return s.setEnabled(ctx, in, true)
}

func (s *Service) adminResetUserPassword(ctx context.Context, in *adminUserInput) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	if u.Status == statusUnconfirmed {
		return nil, invalidParam("Cannot reset password for the user as there is no registered/verified email or phone_number")
	}
	var to recipient
	for _, attr := range []string{"email", "phone_number"} {
		if u.verified(attr) && u.Attrs[attr] != "" {
			to = recipientFor(attr, u.Attrs[attr])
			break
		}
	}
	if to.to == "" {
		return nil, invalidParam("Cannot reset password for the user as there is no registered/verified email or phone_number")
	}
	if _, err := s.sendReset(ctx, sc, p, "", u, to, purposeForgotPassword, in.ClientMetadata); err != nil {
		return nil, err
	}
	_, err = s.updateUser(ctx, sc, p, u.Username, func(u *user) error { u.Status = statusReset; return nil })
	return &struct{}{}, err
}

func (s *Service) adminUserGlobalSignOut(ctx context.Context, in *adminUserInput) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	return &struct{}{}, s.revokeUserTokens(ctx, sc, p.Pool.Id, u.Username)
}

// Groups of a user.

type groupMemberInput struct {
	UserPoolId string `json:"UserPoolId"`
	Username   string `json:"Username"`
	GroupName  string `json:"GroupName"`
}

func (s *Service) adminAddUserToGroup(ctx context.Context, in *groupMemberInput) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	if _, err := s.loadGroup(ctx, sc, p.Pool.Id, in.GroupName); err != nil {
		return nil, err
	}
	_, err = sc.db.ExecContext(ctx, `INSERT OR IGNORE INTO cognito_members (pool_id, group_name, username) VALUES (?, ?, ?)`, p.Pool.Id, in.GroupName, u.Username)
	return &struct{}{}, err
}

func (s *Service) adminRemoveUserFromGroup(ctx context.Context, in *groupMemberInput) (*struct{}, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	if _, err := s.loadGroup(ctx, sc, p.Pool.Id, in.GroupName); err != nil {
		return nil, err
	}
	_, err = sc.db.ExecContext(ctx, `DELETE FROM cognito_members WHERE pool_id = ? AND group_name = ? AND username = ?`, p.Pool.Id, in.GroupName, u.Username)
	return &struct{}{}, err
}

type adminListGroupsInput struct {
	UserPoolId string `json:"UserPoolId"`
	Username   string `json:"Username"`
	Limit      int    `json:"Limit"`
	NextToken  string `json:"NextToken"`
}

func (s *Service) adminListGroupsForUser(ctx context.Context, in *adminListGroupsInput) (*listGroupsOutput, error) {
	sc, p, u, err := s.adminUser(ctx, in.UserPoolId, in.Username)
	if err != nil {
		return nil, err
	}
	groups, err := s.groupsOf(ctx, sc, p.Pool.Id, u.Username)
	if err != nil {
		return nil, err
	}
	page, next, err := paginate(groups, in.Limit, in.NextToken)
	return &listGroupsOutput{page, next}, err
}

// Listing.

type listUsersInput struct {
	UserPoolId      string   `json:"UserPoolId"`
	AttributesToGet []string `json:"AttributesToGet"`
	Limit           int      `json:"Limit"`
	PaginationToken string   `json:"PaginationToken"`
	Filter          string   `json:"Filter"`
}

type listUsersOutput struct {
	Users           []userType `json:"Users"`
	PaginationToken string     `json:"PaginationToken,omitempty"`
}

// filterValue is the value of a filterable attribute for a user.
func (p *poolRecord) filterValue(u *user, attr string) (string, bool) {
	switch attr {
	case "username":
		return u.Username, true
	case "cognito:user_status":
		return u.Status, true
	case "status":
		if u.Disabled {
			return "Disabled", true
		}
		return "Enabled", true
	}
	v, ok := u.Attrs[attr]
	return v, ok
}

func (s *Service) listUsers(ctx context.Context, in *listUsersInput) (*listUsersOutput, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	filter, err := parseFilter(in.Filter)
	if err != nil {
		return nil, err
	}
	if in.Limit < 0 || in.Limit > 60 {
		return nil, invalidParam("1 validation error detected: Value '%d' at 'limit' failed to satisfy constraint: Member must have value less than or equal to 60", in.Limit)
	}
	all, err := s.allUsers(ctx, sc, p)
	if err != nil {
		return nil, err
	}
	var matched []userType
	for _, u := range all {
		if filter != nil {
			v, ok := p.filterValue(u, filter.Attr)
			if filter.Attr == "username" && !p.caseSensitive() {
				v, filter.Value = strings.ToLower(v), strings.ToLower(filter.Value)
			}
			if !filter.Match(v, ok) {
				continue
			}
		}
		matched = append(matched, u.userType(in.AttributesToGet))
	}
	page, next, err := paginate(matched, in.Limit, in.PaginationToken)
	return &listUsersOutput{page, next}, err
}

type listUsersInGroupInput struct {
	UserPoolId string `json:"UserPoolId"`
	GroupName  string `json:"GroupName"`
	Limit      int    `json:"Limit"`
	NextToken  string `json:"NextToken"`
}

type listUsersInGroupOutput struct {
	Users     []userType `json:"Users"`
	NextToken string     `json:"NextToken,omitempty"`
}

func (s *Service) listUsersInGroup(ctx context.Context, in *listUsersInGroupInput) (*listUsersInGroupOutput, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if _, err := s.loadGroup(ctx, sc, p.Pool.Id, in.GroupName); err != nil {
		return nil, err
	}
	rows, err := sc.db.QueryContext(ctx, `SELECT username FROM cognito_members WHERE pool_id = ? AND group_name = ?`, p.Pool.Id, in.GroupName)
	if err != nil {
		return nil, err
	}
	var members []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		members = append(members, n)
	}
	rows.Close()
	all, err := s.allUsers(ctx, sc, p)
	if err != nil {
		return nil, err
	}
	var users []userType
	for _, u := range all {
		if slices.Contains(members, u.Username) {
			users = append(users, u.userType(nil))
		}
	}
	page, next, err := paginate(users, in.Limit, in.NextToken)
	return &listUsersInGroupOutput{page, next}, err
}

func (s *Service) registerAdmin() {
	protocol.Register(s.table, "AdminCreateUser", s.adminCreateUser)
	protocol.Register(s.table, "AdminGetUser", s.adminGetUser)
	protocol.Register(s.table, "AdminDeleteUser", s.adminDeleteUser)
	protocol.Register(s.table, "AdminConfirmSignUp", s.adminConfirmSignUp)
	protocol.Register(s.table, "AdminSetUserPassword", s.adminSetUserPassword)
	protocol.Register(s.table, "AdminUpdateUserAttributes", s.adminUpdateUserAttributes)
	protocol.Register(s.table, "AdminDeleteUserAttributes", s.adminDeleteUserAttributes)
	protocol.Register(s.table, "AdminDisableUser", s.adminDisableUser)
	protocol.Register(s.table, "AdminEnableUser", s.adminEnableUser)
	protocol.Register(s.table, "AdminResetUserPassword", s.adminResetUserPassword)
	protocol.Register(s.table, "AdminUserGlobalSignOut", s.adminUserGlobalSignOut)
	protocol.Register(s.table, "AdminAddUserToGroup", s.adminAddUserToGroup)
	protocol.Register(s.table, "AdminRemoveUserFromGroup", s.adminRemoveUserFromGroup)
	protocol.Register(s.table, "AdminListGroupsForUser", s.adminListGroupsForUser)
	protocol.Register(s.table, "ListUsers", s.listUsers)
	protocol.Register(s.table, "ListUsersInGroup", s.listUsersInGroup)
}
