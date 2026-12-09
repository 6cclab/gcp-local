package cognito

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
	"net/mail"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

// User statuses, as Cognito reports them.
const (
	statusUnconfirmed = "UNCONFIRMED"
	statusConfirmed   = "CONFIRMED"
	statusForce       = "FORCE_CHANGE_PASSWORD"
	statusReset       = "RESET_REQUIRED"
)

// Kinds of code a user can hold.
const (
	codeConfirm = "confirm"
	codeReset   = "reset"
	codeAttr    = "attribute:" // + attribute name
)

// Codes expire after a day, and a password reset's after an hour.
const (
	confirmCodeLife = 24 * time.Hour
	resetCodeLife   = time.Hour
	mfaCodeLife     = 3 * time.Minute
)

type codeRecord struct {
	Code    string `json:"code"`
	Expires int64  `json:"expires"`        // unix milliseconds
	Attr    string `json:"attr,omitempty"` // the attribute the code was sent to
}

// user is a pool user as stored. The password is a salted hash, and the SRP
// verifier is what USER_SRP_AUTH checks.
type passwordRecord struct{ Salt, Hash []byte }

type user struct {
	Passkeys          []passkey          `json:"passkeys,omitempty"`
	Devices           map[string]device  `json:"devices,omitempty"`
	PasswordHistory   []passwordRecord   `json:"passwordHistory,omitempty"`
	PendingAttributes map[string]string  `json:"pendingAttributes,omitempty"`
	Identities        []externalIdentity `json:"identities,omitempty"`
	Username          string             `json:"username"`
	Attrs             map[string]string  `json:"attrs"`
	Status            string             `json:"status"`
	Disabled          bool               `json:"disabled,omitempty"`
	Created           int64              `json:"created"`
	Modified          int64              `json:"modified"`

	PassSalt    []byte `json:"passSalt,omitempty"`
	PassHash    []byte `json:"passHash,omitempty"`
	SRPSalt     string `json:"srpSalt,omitempty"`
	SRPVerifier string `json:"srpVerifier,omitempty"`
	PassSet     int64  `json:"passSet,omitempty"` // when the password was set, unix milliseconds

	Codes map[string]codeRecord `json:"codes,omitempty"`

	TOTPSecret   []byte `json:"totpSecret,omitempty"`
	TOTPVerified bool   `json:"totpVerified,omitempty"`
	TOTPEnabled  bool   `json:"totpEnabled,omitempty"`
	TOTPStep     int64  `json:"totpStep,omitempty"`
	SMSEnabled   bool   `json:"smsEnabled,omitempty"`
	PreferredMFA string `json:"preferredMfa,omitempty"`
}

func (u *user) sub() string { return u.Attrs["sub"] }

func (u *user) verified(attr string) bool { return u.Attrs[attr+"_verified"] == "true" }

func (u *user) touch(now time.Time) { u.Modified = now.UnixMilli() }

// ukey is the key a username is stored under: case-folded unless the pool
// is case sensitive.
func (p *poolRecord) ukey(name string) string {
	if p.caseSensitive() {
		return name
	}
	return strings.ToLower(name)
}

func (s *Service) saveUser(ctx context.Context, sc scope, p *poolRecord, u *user) error {
	data, err := json.Marshal(u)
	if err != nil {
		return err
	}
	_, err = sc.db.ExecContext(ctx, `INSERT INTO cognito_users (pool_id, username, data) VALUES (?, ?, ?)
		ON CONFLICT (pool_id, username) DO UPDATE SET data = excluded.data`, p.Pool.Id, p.ukey(u.Username), data)
	return err
}

func insertUser(ctx context.Context, db queryer, p *poolRecord, u *user) error {
	data, err := json.Marshal(u)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO cognito_users (pool_id, username, data) VALUES (?, ?, ?)`, p.Pool.Id, p.ukey(u.Username), data)
	return err
}

func (s *Service) allUsers(ctx context.Context, sc scope, p *poolRecord) ([]*user, error) {
	rows, err := sc.db.QueryContext(ctx, `SELECT data FROM cognito_users WHERE pool_id = ? ORDER BY id`, p.Pool.Id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*user
	for rows.Next() {
		var data []byte
		u := new(user)
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Service) countUsers(ctx context.Context, sc scope, poolID string) (n int, err error) {
	err = sc.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cognito_users WHERE pool_id = ?`, poolID).Scan(&n)
	return n, err
}

func (s *Service) loadUserByKey(ctx context.Context, sc scope, p *poolRecord, key string) (*user, error) {
	var data []byte
	err := sc.db.QueryRowContext(ctx, `SELECT data FROM cognito_users WHERE pool_id = ? AND username = ?`, p.Pool.Id, key).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u := new(user)
	return u, json.Unmarshal(data, u)
}

// findUser looks a user up by what they type to sign in: the username, or
// an email, phone number or preferred username the pool lets them use. It
// returns nil when there is no such user.
func (s *Service) findUser(ctx context.Context, sc scope, p *poolRecord, name string) (*user, error) {
	if name == "" {
		return nil, nil
	}
	u, err := s.loadUserByKey(ctx, sc, p, p.ukey(name))
	if err != nil || u != nil {
		return u, err
	}
	all, err := s.allUsers(ctx, sc, p)
	if err != nil {
		return nil, err
	}
	same := func(a, b string) bool {
		if p.caseSensitive() {
			return a == b
		}
		return strings.EqualFold(a, b)
	}
	for _, c := range all {
		if c.sub() == name {
			return c, nil
		}
	}
	for _, c := range all {
		for _, attr := range []string{"email", "phone_number", "preferred_username"} {
			byUsername := p.hasUsernameAttr(attr)
			byAlias := slices.Contains(p.Pool.AliasAttributes, attr) && (attr == "preferred_username" || c.verified(attr))
			if (byUsername || byAlias) && c.Attrs[attr] != "" && same(c.Attrs[attr], name) {
				return c, nil
			}
		}
	}
	return nil, nil
}

// requireUser is findUser for calls where a missing user is an error.
func (s *Service) requireUser(ctx context.Context, sc scope, p *poolRecord, name string) (*user, error) {
	u, err := s.findUser(ctx, sc, p, name)
	if err == nil && u == nil {
		return nil, userNotFound()
	}
	return u, err
}

// updateUser applies fn to the stored user and saves the result. fn must
// not call out: the lock stays held while it runs.
func (s *Service) updateUser(ctx context.Context, sc scope, p *poolRecord, username string, fn func(u *user) error) (*user, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, err := s.loadUserByKey(ctx, sc, p, p.ukey(username))
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, userNotFound()
	}
	if err := fn(u); err != nil {
		return nil, err
	}
	u.touch(s.now())
	return u, s.saveUser(ctx, sc, p, u)
}

// setPassword stores a password's hash and SRP verifier.
func (s *Service) setPassword(p *poolRecord, u *user, password string) {
	if n := p.policy().PasswordHistorySize; n != nil && *n > 0 && len(u.PassHash) > 0 {
		u.PasswordHistory = append([]passwordRecord{{Salt: u.PassSalt, Hash: u.PassHash}}, u.PasswordHistory...)
		u.PasswordHistory = u.PasswordHistory[:min(len(u.PasswordHistory), *n-1)]
	} else {
		u.PasswordHistory = nil
	}
	u.PassSalt = s.read(16)
	u.PassHash = hashPassword(password, u.PassSalt)
	salt := new(big.Int).SetBytes(s.read(16))
	u.SRPSalt = salt.Text(16)
	u.SRPVerifier = srpVerifier(poolName(p.Pool.Id), u.Username, password, salt).Text(16)
	u.PassSet = s.now().UnixMilli()
}

func checkPasswordHistory(p *poolRecord, u *user, password string) error {
	n := p.policy().PasswordHistorySize
	if n == nil || *n <= 0 {
		return nil
	}
	history := u.PasswordHistory[:min(len(u.PasswordHistory), *n-1)]
	if u.passwordMatches(password) || slices.ContainsFunc(history, func(old passwordRecord) bool { return samePassword(password, old.Salt, old.Hash) }) {
		return fail("PasswordHistoryPolicyViolationException", "Password was used previously.")
	}
	return nil
}

func (u *user) passwordMatches(password string) bool {
	return len(u.PassHash) > 0 && samePassword(password, u.PassSalt, u.PassHash)
}

// tempPasswordExpired reports whether an admin-set temporary password is
// past the pool's TemporaryPasswordValidityDays.
func (s *Service) tempPasswordExpired(p *poolRecord, u *user) bool {
	if u.Status != statusForce {
		return false
	}
	days := p.policy().TemporaryPasswordValidityDays
	return s.now().UnixMilli() > u.PassSet+int64(days)*24*int64(time.Hour/time.Millisecond)
}

// code makes a one-time code and keeps it on the user.
func (s *Service) newCode(u *user, kind, attr string, life time.Duration) string {
	if u.Codes == nil {
		u.Codes = map[string]codeRecord{}
	}
	c := s.code()
	u.Codes[kind] = codeRecord{Code: c, Expires: s.now().Add(life).UnixMilli(), Attr: attr}
	return c
}

// checkCode compares a submitted code with the user's. Spent codes can't be
// used again, and a wrong guess leaves the code in place.
func (s *Service) checkCode(u *user, kind, submitted string) (attr string, err error) {
	rec, ok := u.Codes[kind]
	if !ok {
		return "", fail("ExpiredCodeException", "Invalid code provided, please request a code again.")
	}
	if s.now().UnixMilli() > rec.Expires {
		return "", fail("ExpiredCodeException", "Invalid code provided, please request a code again.")
	}
	if subtle.ConstantTimeCompare([]byte(rec.Code), []byte(submitted)) != 1 {
		return "", fail("CodeMismatchException", "Invalid verification code provided, please try again.")
	}
	delete(u.Codes, kind)
	return rec.Attr, nil
}

// Attributes.

type attributeType struct {
	Name  string `json:"Name"`
	Value string `json:"Value,omitempty"`
}

func attrMap(list []attributeType) map[string]string {
	m := make(map[string]string, len(list))
	for _, a := range list {
		m[a.Name] = a.Value
	}
	return m
}

// attrList is a user's attributes with sub first, then the rest by name.
func attrList(attrs map[string]string, only []string) []attributeType {
	out := []attributeType{}
	for _, k := range sortedKeys(attrs) {
		if len(only) > 0 && !slices.Contains(only, k) && k != "sub" {
			continue
		}
		out = append(out, attributeType{k, attrs[k]})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name == "sub" && out[j].Name != "sub" })
	return out
}

func (p *poolRecord) schemaFor(name string) *schemaAttr {
	for i := range p.Pool.SchemaAttributes {
		if p.Pool.SchemaAttributes[i].Name == name {
			return &p.Pool.SchemaAttributes[i]
		}
	}
	return nil
}

func nonConforming(format string, args ...any) error {
	return invalidParam("Attributes did not conform to the schema: "+format, args...)
}

// checkAttrValue checks one attribute's value against its schema entry.
func checkAttrValue(sa *schemaAttr, value string) error {
	switch sa.AttributeDataType {
	case "Number":
		n, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return nonConforming("%s: Value is not a number", sa.Name)
		}
		if c := sa.NumberAttributeConstraints; c != nil {
			if min, err := strconv.ParseFloat(c.MinValue, 64); err == nil && n < min {
				return nonConforming("%s: Value must be at least %s", sa.Name, c.MinValue)
			}
			if max, err := strconv.ParseFloat(c.MaxValue, 64); err == nil && n > max {
				return nonConforming("%s: Value must be at most %s", sa.Name, c.MaxValue)
			}
		}
	case "Boolean":
		if value != "true" && value != "false" {
			return nonConforming("%s: Value must be true or false", sa.Name)
		}
	case "String":
		if c := sa.StringAttributeConstraints; c != nil {
			if min, err := strconv.Atoi(c.MinLength); err == nil && len(value) < min {
				return nonConforming("%s: String is shorter than the minimum length of %d", sa.Name, min)
			}
			if max, err := strconv.Atoi(c.MaxLength); err == nil && len(value) > max {
				return nonConforming("%s: String is longer than the maximum length of %d", sa.Name, max)
			}
		}
	}
	return nil
}

// checkAttrs validates attributes a caller sets. current is the user's
// attributes when this is an update, which immutable attributes can't change.
// requireAll makes the pool's required attributes mandatory (sign-up).
func (p *poolRecord) checkAttrs(set map[string]string, current map[string]string, requireAll bool) error {
	for _, name := range sortedKeys(set) {
		sa := p.schemaFor(name)
		if sa == nil {
			return nonConforming("Type for attribute {%s} could not be determined", name)
		}
		if name == "sub" {
			return invalidParam("Cannot modify the non-mutable attribute sub.")
		}
		if err := checkAttrValue(sa, set[name]); err != nil {
			return err
		}
		if current != nil && sa.Mutable != nil && !*sa.Mutable {
			if old, had := current[name]; had && old != set[name] {
				return invalidParam("user.%s: Attribute cannot be updated. (changing an immutable attribute)", name)
			}
		}
	}
	if requireAll {
		for _, sa := range p.Pool.SchemaAttributes {
			if sa.Required != nil && *sa.Required && sa.Name != "sub" {
				if _, ok := set[sa.Name]; !ok && !(sa.Name == "email" && p.hasUsernameAttr("email")) && !(sa.Name == "phone_number" && p.hasUsernameAttr("phone_number")) {
					return nonConforming("%s: The attribute is required", sa.Name)
				}
			}
		}
	}
	return nil
}

func validEmail(s string) bool {
	a, err := mail.ParseAddress(s)
	return err == nil && a.Address == s && strings.Contains(s[strings.LastIndex(s, "@"):], ".")
}

var phonePattern = func(s string) bool {
	if len(s) < 8 || len(s) > 16 || s[0] != '+' {
		return false
	}
	for _, r := range s[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// checkContact checks the formats Cognito requires for email and phone
// number attributes.
func checkContact(attrs map[string]string) error {
	if v, ok := attrs["email"]; ok && v != "" && !validEmail(v) {
		return invalidParam("Invalid email address format.")
	}
	if v, ok := attrs["phone_number"]; ok && v != "" && !phonePattern(v) {
		return invalidParam("Invalid phone number format.")
	}
	return nil
}

// userType is a user as the list and admin calls return them.
type userType struct {
	Username             string          `json:"Username"`
	Attributes           []attributeType `json:"Attributes"`
	UserCreateDate       protocol.Time   `json:"UserCreateDate"`
	UserLastModifiedDate protocol.Time   `json:"UserLastModifiedDate"`
	Enabled              bool            `json:"Enabled"`
	UserStatus           string          `json:"UserStatus"`
	MFAOptions           []mfaOption     `json:"MFAOptions,omitempty"`
}

type mfaOption struct {
	DeliveryMedium string `json:"DeliveryMedium"`
	AttributeName  string `json:"AttributeName"`
}

func (u *user) userType(only []string) userType {
	return userType{Username: u.Username, Attributes: attrList(u.Attrs, only),
		UserCreateDate: protocol.At(time.UnixMilli(u.Created)), UserLastModifiedDate: protocol.At(time.UnixMilli(u.Modified)),
		Enabled: !u.Disabled, UserStatus: u.Status}
}

// mfaSettings lists the MFA types a user has turned on and the preferred one.
func (u *user) mfaSettings() (list []string, preferred string) {
	if u.SMSEnabled {
		list = append(list, "SMS_MFA")
	}
	if u.TOTPEnabled {
		list = append(list, "SOFTWARE_TOKEN_MFA")
	}
	return list, u.PreferredMFA
}

// newUser builds a user with a fresh sub. The caller sets the password and
// saves it.
func (s *Service) newUser(p *poolRecord, username string, attrs map[string]string, status string) *user {
	now := s.now().UnixMilli()
	sub := s.uuid()
	u := &user{Username: username, Attrs: map[string]string{}, Status: status, Created: now, Modified: now}
	for k, v := range attrs {
		u.Attrs[k] = v
	}
	u.Attrs["sub"] = sub
	if p.hasUsernameAttr("email") || p.hasUsernameAttr("phone_number") {
		u.Username = sub
	}
	for _, v := range []string{"email", "phone_number"} {
		if u.Attrs[v] != "" && u.Attrs[v+"_verified"] == "" {
			u.Attrs[v+"_verified"] = "false"
		}
	}
	return u
}

// resolveNewUsername reads the Username a sign-up or admin create gives, and
// the attribute it stands for when the pool signs in by email or phone number.
func (p *poolRecord) resolveNewUsername(name string, attrs map[string]string) error {
	switch {
	case p.hasUsernameAttr("email") && p.hasUsernameAttr("phone_number"):
		if validEmail(name) {
			attrs["email"] = name
		} else if phonePattern(name) {
			attrs["phone_number"] = name
		} else {
			return invalidParam("Username should be either an email or a phone number.")
		}
	case p.hasUsernameAttr("email"):
		if !validEmail(name) {
			return invalidParam("Username should be an email.")
		}
		attrs["email"] = name
	case p.hasUsernameAttr("phone_number"):
		if !phonePattern(name) {
			return invalidParam("Username should be a phone number.")
		}
		attrs["phone_number"] = name
	case slices.Contains(p.Pool.AliasAttributes, "email") && validEmail(name):
		return invalidParam("Username cannot be of email format, since user pool is configured for email alias.")
	case slices.Contains(p.Pool.AliasAttributes, "phone_number") && phonePattern(name):
		return invalidParam("Username cannot be of phone number format, since user pool is configured for phone number alias.")
	}
	if name == "" || len(name) > 128 || strings.ContainsAny(name, " \t\n") && !p.hasUsernameAttr("email") {
		return invalidParam("1 validation error detected: Value '%s' at 'username' failed to satisfy constraint: Member must satisfy regular expression pattern: [\\p{L}\\p{M}\\p{S}\\p{N}\\p{P}]+", name)
	}
	return nil
}
