package cognito

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/6cclab/stackyard/pkg/aws/awslocal"
	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const (
	poolIDChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	idChars     = "abcdefghijklmnopqrstuvwxyz0123456789"
)

var poolIDPattern = regexp.MustCompile(`^[a-z]{2}(?:-[a-z]+)+-\d_[A-Za-z0-9]{9}$`)

// isPoolID reports whether s is shaped like a user pool ID.
func isPoolID(s string) bool { return poolIDPattern.MatchString(s) }

type passwordPolicy struct {
	MinimumLength                 int   `json:"MinimumLength"`
	RequireUppercase              *bool `json:"RequireUppercase,omitempty"`
	RequireLowercase              *bool `json:"RequireLowercase,omitempty"`
	RequireNumbers                *bool `json:"RequireNumbers,omitempty"`
	RequireSymbols                *bool `json:"RequireSymbols,omitempty"`
	PasswordHistorySize           *int  `json:"PasswordHistorySize,omitempty"`
	TemporaryPasswordValidityDays int   `json:"TemporaryPasswordValidityDays"`
}

type policies struct {
	PasswordPolicy *passwordPolicy `json:"PasswordPolicy,omitempty"`
	SignInPolicy   json.RawMessage `json:"SignInPolicy,omitempty"`
}

type preTokenConfig struct {
	LambdaVersion string `json:"LambdaVersion,omitempty"`
	LambdaArn     string `json:"LambdaArn,omitempty"`
}

type lambdaConfig struct {
	PreSignUp                   string          `json:"PreSignUp,omitempty"`
	CustomMessage               string          `json:"CustomMessage,omitempty"`
	PostConfirmation            string          `json:"PostConfirmation,omitempty"`
	PreAuthentication           string          `json:"PreAuthentication,omitempty"`
	PostAuthentication          string          `json:"PostAuthentication,omitempty"`
	DefineAuthChallenge         string          `json:"DefineAuthChallenge,omitempty"`
	CreateAuthChallenge         string          `json:"CreateAuthChallenge,omitempty"`
	VerifyAuthChallengeResponse string          `json:"VerifyAuthChallengeResponse,omitempty"`
	PreTokenGeneration          string          `json:"PreTokenGeneration,omitempty"`
	UserMigration               string          `json:"UserMigration,omitempty"`
	PreTokenGenerationConfig    *preTokenConfig `json:"PreTokenGenerationConfig,omitempty"`
	CustomSMSSender             json.RawMessage `json:"CustomSMSSender,omitempty"`
	CustomEmailSender           json.RawMessage `json:"CustomEmailSender,omitempty"`
	KMSKeyID                    string          `json:"KMSKeyID,omitempty"`
}

// arn is the function a trigger calls, by the name Cognito's API gives it.
func (l *lambdaConfig) arn(trigger string) string {
	if l == nil {
		return ""
	}
	switch trigger {
	case "PreSignUp":
		return l.PreSignUp
	case "CustomMessage":
		return l.CustomMessage
	case "PostConfirmation":
		return l.PostConfirmation
	case "PreAuthentication":
		return l.PreAuthentication
	case "PostAuthentication":
		return l.PostAuthentication
	case "DefineAuthChallenge":
		return l.DefineAuthChallenge
	case "CreateAuthChallenge":
		return l.CreateAuthChallenge
	case "VerifyAuthChallengeResponse":
		return l.VerifyAuthChallengeResponse
	case "UserMigration":
		return l.UserMigration
	case "PreTokenGeneration":
		if l.PreTokenGenerationConfig != nil && l.PreTokenGenerationConfig.LambdaArn != "" {
			return l.PreTokenGenerationConfig.LambdaArn
		}
		return l.PreTokenGeneration
	}
	return ""
}

type verificationTemplate struct {
	SmsMessage         string `json:"SmsMessage,omitempty"`
	EmailMessage       string `json:"EmailMessage,omitempty"`
	EmailSubject       string `json:"EmailSubject,omitempty"`
	EmailMessageByLink string `json:"EmailMessageByLink,omitempty"`
	EmailSubjectByLink string `json:"EmailSubjectByLink,omitempty"`
	DefaultEmailOption string `json:"DefaultEmailOption,omitempty"`
}

type inviteTemplate struct {
	SMSMessage   string `json:"SMSMessage,omitempty"`
	EmailMessage string `json:"EmailMessage,omitempty"`
	EmailSubject string `json:"EmailSubject,omitempty"`
}

type adminCreateConfig struct {
	AllowAdminCreateUserOnly  bool            `json:"AllowAdminCreateUserOnly"`
	UnusedAccountValidityDays int             `json:"UnusedAccountValidityDays,omitempty"`
	InviteMessageTemplate     *inviteTemplate `json:"InviteMessageTemplate,omitempty"`
}

type recoveryMechanism struct {
	Priority int    `json:"Priority"`
	Name     string `json:"Name"`
}

type accountRecovery struct {
	RecoveryMechanisms []recoveryMechanism `json:"RecoveryMechanisms"`
}

type usernameConfig struct {
	CaseSensitive bool `json:"CaseSensitive"`
}

// poolConfig is what CreateUserPool and UpdateUserPool both set. Members
// that aws-local only stores are raw JSON, which describe returns as sent.
type poolConfig struct {
	Policies                    *policies             `json:"Policies,omitempty"`
	DeletionProtection          string                `json:"DeletionProtection,omitempty"`
	LambdaConfig                *lambdaConfig         `json:"LambdaConfig,omitempty"`
	AutoVerifiedAttributes      []string              `json:"AutoVerifiedAttributes,omitempty"`
	SmsVerificationMessage      string                `json:"SmsVerificationMessage,omitempty"`
	EmailVerificationMessage    string                `json:"EmailVerificationMessage,omitempty"`
	EmailVerificationSubject    string                `json:"EmailVerificationSubject,omitempty"`
	VerificationMessageTemplate *verificationTemplate `json:"VerificationMessageTemplate,omitempty"`
	SmsAuthenticationMessage    string                `json:"SmsAuthenticationMessage,omitempty"`
	MfaConfiguration            string                `json:"MfaConfiguration,omitempty"`
	UserAttributeUpdateSettings json.RawMessage       `json:"UserAttributeUpdateSettings,omitempty"`
	DeviceConfiguration         json.RawMessage       `json:"DeviceConfiguration,omitempty"`
	EmailConfiguration          json.RawMessage       `json:"EmailConfiguration,omitempty"`
	SmsConfiguration            json.RawMessage       `json:"SmsConfiguration,omitempty"`
	UserPoolTags                map[string]string     `json:"UserPoolTags,omitempty"`
	AdminCreateUserConfig       *adminCreateConfig    `json:"AdminCreateUserConfig,omitempty"`
	UserPoolAddOns              json.RawMessage       `json:"UserPoolAddOns,omitempty"`
	AccountRecoverySetting      *accountRecovery      `json:"AccountRecoverySetting,omitempty"`
	UserPoolTier                string                `json:"UserPoolTier,omitempty"`
}

type numConstraints struct {
	MinValue string `json:"MinValue,omitempty"`
	MaxValue string `json:"MaxValue,omitempty"`
}

type strConstraints struct {
	MinLength string `json:"MinLength,omitempty"`
	MaxLength string `json:"MaxLength,omitempty"`
}

type schemaAttr struct {
	Name                       string          `json:"Name"`
	AttributeDataType          string          `json:"AttributeDataType,omitempty"`
	DeveloperOnlyAttribute     *bool           `json:"DeveloperOnlyAttribute,omitempty"`
	Mutable                    *bool           `json:"Mutable,omitempty"`
	Required                   *bool           `json:"Required,omitempty"`
	NumberAttributeConstraints *numConstraints `json:"NumberAttributeConstraints,omitempty"`
	StringAttributeConstraints *strConstraints `json:"StringAttributeConstraints,omitempty"`
}

// userPool is a user pool as DescribeUserPool returns it.
type userPool struct {
	Id     string `json:"Id"`
	Name   string `json:"Name"`
	Arn    string `json:"Arn"`
	Status string `json:"Status,omitempty"`
	poolConfig
	SchemaAttributes       []schemaAttr    `json:"SchemaAttributes"`
	UsernameAttributes     []string        `json:"UsernameAttributes,omitempty"`
	AliasAttributes        []string        `json:"AliasAttributes,omitempty"`
	UsernameConfiguration  *usernameConfig `json:"UsernameConfiguration,omitempty"`
	Domain                 string          `json:"Domain,omitempty"`
	CustomDomain           string          `json:"CustomDomain,omitempty"`
	EstimatedNumberOfUsers int             `json:"EstimatedNumberOfUsers"`
	CreationDate           protocol.Time   `json:"CreationDate"`
	LastModifiedDate       protocol.Time   `json:"LastModifiedDate"`
}

// poolRecord is what a pool's row holds: the pool and its signing key.
type poolRecord struct {
	Pool    userPool `json:"pool"`
	KeyID   string   `json:"kid"`
	KeyDER  []byte   `json:"key"`
	Account string   `json:"account"`

	key *rsa.PrivateKey
}

func (p *poolRecord) region() string { return p.Pool.Id[:strings.Index(p.Pool.Id, "_")] }

func (p *poolRecord) caseSensitive() bool {
	return p.Pool.UsernameConfiguration != nil && p.Pool.UsernameConfiguration.CaseSensitive
}

func (p *poolRecord) policy() passwordPolicy { return *p.Pool.Policies.PasswordPolicy }

func (p *poolRecord) hasUsernameAttr(name string) bool {
	return slices.Contains(p.Pool.UsernameAttributes, name)
}

func (p *poolRecord) autoVerifies(attr string) bool {
	return slices.Contains(p.Pool.AutoVerifiedAttributes, attr)
}

func (p *poolRecord) mfa() string {
	if p.Pool.MfaConfiguration == "" {
		return "OFF"
	}
	return p.Pool.MfaConfiguration
}

func pbool(b bool) *bool { return &b }

// standardAttrs are the attributes every pool has.
var standardAttrs = []struct{ name, typ string }{
	{"sub", "String"}, {"name", "String"}, {"given_name", "String"}, {"family_name", "String"},
	{"middle_name", "String"}, {"nickname", "String"}, {"preferred_username", "String"},
	{"profile", "String"}, {"picture", "String"}, {"website", "String"}, {"email", "String"},
	{"email_verified", "Boolean"}, {"gender", "String"}, {"birthdate", "String"},
	{"zoneinfo", "String"}, {"locale", "String"}, {"phone_number", "String"},
	{"phone_number_verified", "Boolean"}, {"address", "String"}, {"updated_at", "Number"},
}

func standardAttr(name string) (typ string, ok bool) {
	for _, a := range standardAttrs {
		if a.name == name {
			return a.typ, true
		}
	}
	return "", false
}

// defaultSchema is the attribute list of a new pool, with the changes the
// request's Schema makes to standard attributes and its custom attributes.
func defaultSchema(requested []schemaAttr) ([]schemaAttr, error) {
	var out []schemaAttr
	custom := []schemaAttr{}
	byName := map[string]schemaAttr{}
	for _, r := range requested {
		if _, dup := byName[r.Name]; dup {
			return nil, invalidParam("Duplicate attribute name %s in the schema.", r.Name)
		}
		byName[r.Name] = r
	}
	for _, std := range standardAttrs {
		a := schemaAttr{Name: std.name, AttributeDataType: std.typ,
			DeveloperOnlyAttribute: pbool(false), Mutable: pbool(std.name != "sub"), Required: pbool(std.name == "sub")}
		switch std.typ {
		case "String":
			min := "0"
			if std.name == "sub" {
				min = "1"
			}
			a.StringAttributeConstraints = &strConstraints{MinLength: min, MaxLength: "2048"}
			if std.name == "birthdate" {
				a.StringAttributeConstraints = &strConstraints{MinLength: "10", MaxLength: "10"}
			}
		case "Number":
			a.NumberAttributeConstraints = &numConstraints{MinValue: "0"}
		}
		if r, ok := byName[std.name]; ok {
			if std.name == "sub" {
				return nil, invalidParam("Attribute sub can't be changed.")
			}
			if r.Required != nil {
				a.Required = r.Required
			}
			if r.Mutable != nil {
				a.Mutable = r.Mutable
			}
			if r.StringAttributeConstraints != nil && std.typ == "String" {
				a.StringAttributeConstraints = r.StringAttributeConstraints
			}
		}
		out = append(out, a)
	}
	for _, r := range requested {
		if _, std := standardAttr(r.Name); std {
			continue
		}
		name := strings.TrimPrefix(r.Name, "custom:")
		if _, left := byName[r.Name]; !left {
			continue
		}
		if name == "" || len(name) > 20 {
			return nil, invalidParam("Custom attribute names must be 1 to 20 characters.")
		}
		a := schemaAttr{Name: "custom:" + name, AttributeDataType: r.AttributeDataType,
			DeveloperOnlyAttribute: pbool(false), Mutable: pbool(true), Required: pbool(false)}
		if a.AttributeDataType == "" {
			a.AttributeDataType = "String"
		}
		if r.DeveloperOnlyAttribute != nil {
			a.DeveloperOnlyAttribute = r.DeveloperOnlyAttribute
		}
		if r.Mutable != nil {
			a.Mutable = r.Mutable
		}
		if r.Required != nil && *r.Required {
			return nil, invalidParam("Required custom attributes are not supported currently.")
		}
		switch a.AttributeDataType {
		case "String":
			a.StringAttributeConstraints = &strConstraints{MinLength: "0", MaxLength: "2048"}
			if c := r.StringAttributeConstraints; c != nil {
				if c.MinLength != "" {
					a.StringAttributeConstraints.MinLength = c.MinLength
				}
				if c.MaxLength != "" {
					a.StringAttributeConstraints.MaxLength = c.MaxLength
				}
			}
		case "Number":
			a.NumberAttributeConstraints = r.NumberAttributeConstraints
			if a.NumberAttributeConstraints == nil {
				a.NumberAttributeConstraints = &numConstraints{}
			}
		case "Boolean", "DateTime":
		default:
			return nil, invalidParam("Invalid AttributeDataType %q for attribute %s.", a.AttributeDataType, a.Name)
		}
		custom = append(custom, a)
	}
	return append(out, custom...), nil
}

// defaults fills what Cognito fills in for a pool config.
func (c *poolConfig) defaults() {
	if c.Policies == nil {
		c.Policies = &policies{}
	}
	pp := c.Policies.PasswordPolicy
	// With no policy every rule is on. With one, a rule it leaves out is off:
	// the SDKs leave a false flag out of the request.
	flagDefault := pp == nil
	if pp == nil {
		pp = &passwordPolicy{}
		c.Policies.PasswordPolicy = pp
	}
	if pp.MinimumLength == 0 {
		pp.MinimumLength = 8
	}
	for _, f := range []**bool{&pp.RequireUppercase, &pp.RequireLowercase, &pp.RequireNumbers, &pp.RequireSymbols} {
		if *f == nil {
			*f = pbool(flagDefault)
		}
	}
	if pp.TemporaryPasswordValidityDays == 0 {
		pp.TemporaryPasswordValidityDays = 7
	}
	if c.DeletionProtection == "" {
		c.DeletionProtection = "INACTIVE"
	}
	if c.MfaConfiguration == "" {
		c.MfaConfiguration = "OFF"
	}
	if c.AdminCreateUserConfig == nil {
		c.AdminCreateUserConfig = &adminCreateConfig{}
	}
	if c.AdminCreateUserConfig.UnusedAccountValidityDays == 0 {
		c.AdminCreateUserConfig.UnusedAccountValidityDays = pp.TemporaryPasswordValidityDays
	}
	if c.VerificationMessageTemplate == nil {
		c.VerificationMessageTemplate = &verificationTemplate{}
	}
	if c.VerificationMessageTemplate.DefaultEmailOption == "" {
		c.VerificationMessageTemplate.DefaultEmailOption = "CONFIRM_WITH_CODE"
	}
	if c.AccountRecoverySetting == nil {
		c.AccountRecoverySetting = &accountRecovery{RecoveryMechanisms: []recoveryMechanism{
			{Priority: 1, Name: "verified_email"}, {Priority: 2, Name: "verified_phone_number"}}}
	}
	if len(c.EmailConfiguration) == 0 {
		c.EmailConfiguration = json.RawMessage(`{"EmailSendingAccount":"COGNITO_DEFAULT"}`)
	}
	if c.UserPoolTier == "" {
		c.UserPoolTier = "ESSENTIALS"
	}
}

func (c *poolConfig) validate() error {
	switch c.MfaConfiguration {
	case "", "OFF", "ON", "OPTIONAL":
	default:
		return invalidParam("1 validation error detected: Value '%s' at 'mfaConfiguration' failed to satisfy constraint: Member must satisfy enum value set: [ON, OFF, OPTIONAL]", c.MfaConfiguration)
	}
	switch c.DeletionProtection {
	case "", "ACTIVE", "INACTIVE":
	default:
		return invalidParam("1 validation error detected: Value '%s' at 'deletionProtection' failed to satisfy constraint: Member must satisfy enum value set: [ACTIVE, INACTIVE]", c.DeletionProtection)
	}
	if c.Policies != nil && c.Policies.PasswordPolicy != nil {
		if n := c.Policies.PasswordPolicy.PasswordHistorySize; n != nil && (*n < 0 || *n > 24) {
			return invalidParam("PasswordHistorySize must be between 0 and 24.")
		}
		if n := c.Policies.PasswordPolicy.MinimumLength; n != 0 && (n < 6 || n > 99) {
			return invalidParam("1 validation error detected: Value '%d' at 'policies.passwordPolicy.minimumLength' failed to satisfy constraint: Member must have value greater than or equal to 6", n)
		}
	}
	for _, a := range c.AutoVerifiedAttributes {
		if a != "email" && a != "phone_number" {
			return invalidParam("1 validation error detected: Value '[%s]' at 'autoVerifiedAttributes' failed to satisfy constraint: Member must satisfy enum value set: [phone_number, email]", a)
		}
	}
	return nil
}

type createUserPoolInput struct {
	PoolName string `json:"PoolName"`
	poolConfig
	Schema                []schemaAttr    `json:"Schema"`
	UsernameAttributes    []string        `json:"UsernameAttributes"`
	AliasAttributes       []string        `json:"AliasAttributes"`
	UsernameConfiguration *usernameConfig `json:"UsernameConfiguration"`
}

type userPoolOutput struct {
	UserPool *userPool `json:"UserPool"`
}

func (s *Service) createUserPool(ctx context.Context, in *createUserPoolInput) (*userPoolOutput, error) {
	if in.PoolName == "" || len(in.PoolName) > 128 {
		return nil, invalidParam("1 validation error detected: Value '%s' at 'poolName' failed to satisfy constraint: Member must have length greater than or equal to 1", in.PoolName)
	}
	if err := in.poolConfig.validate(); err != nil {
		return nil, err
	}
	if len(in.UsernameAttributes) > 0 && len(in.AliasAttributes) > 0 {
		return nil, invalidParam("User pool cannot have both username attributes and alias attributes.")
	}
	for _, a := range append(slices.Clone(in.UsernameAttributes), in.AliasAttributes...) {
		if !slices.Contains([]string{"email", "phone_number", "preferred_username"}, a) {
			return nil, invalidParam("1 validation error detected: Value '[%s]' at 'usernameAttributes' failed to satisfy constraint: Member must satisfy enum value set: [phone_number, email]", a)
		}
	}
	schema, err := defaultSchema(in.Schema)
	if err != nil {
		return nil, err
	}
	caller := protocol.CallerFrom(ctx)
	id := caller.Region + "_" + s.randString(poolIDChars, 9)
	key, kid, err := s.newSigningKey()
	if err != nil {
		return nil, err
	}
	der, err := marshalKey(key)
	if err != nil {
		return nil, err
	}
	now := protocol.At(s.now())
	rec := &poolRecord{KeyID: kid, KeyDER: der, Account: caller.Account, key: key, Pool: userPool{
		Id: id, Name: in.PoolName, Arn: awslocal.MakeARN("cognito-idp", caller.Region, caller.Account, "userpool/"+id),
		poolConfig: in.poolConfig, SchemaAttributes: schema, UsernameAttributes: in.UsernameAttributes,
		AliasAttributes: in.AliasAttributes, UsernameConfiguration: in.UsernameConfiguration,
		CreationDate: now, LastModifiedDate: now,
	}}
	rec.Pool.poolConfig.defaults()
	if rec.Pool.UsernameConfiguration == nil {
		rec.Pool.UsernameConfiguration = &usernameConfig{}
	}
	db, err := s.dbs.For(caller.Account)
	if err != nil {
		return nil, err
	}
	if err := putObj(ctx, db, id, "pool", id, rec); err != nil {
		return nil, err
	}
	s.keys.Store(id, key)
	return &userPoolOutput{&rec.Pool}, nil
}

type userPoolIDInput struct {
	UserPoolId string `json:"UserPoolId"`
}

func (s *Service) describeUserPool(ctx context.Context, in *userPoolIDInput) (*userPoolOutput, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	n, err := s.countUsers(ctx, sc, p.Pool.Id)
	if err != nil {
		return nil, err
	}
	out := p.Pool
	out.EstimatedNumberOfUsers = n
	return &userPoolOutput{&out}, nil
}

type updateUserPoolInput struct {
	PoolName   *string `json:"PoolName,omitempty"`
	UserPoolId string  `json:"UserPoolId"`
	poolConfig
}

// updateUserPool sets the pool's configuration to the request's; anything
// the request leaves out goes back to its default, as in Cognito.
func (s *Service) updateUserPool(ctx context.Context, in *updateUserPoolInput) (*struct{}, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if err := in.poolConfig.validate(); err != nil {
		return nil, err
	}
	if in.poolConfig.UserPoolTags == nil {
		in.poolConfig.UserPoolTags = p.Pool.UserPoolTags
	}
	in.poolConfig.defaults()
	if in.PoolName != nil {
		if len(*in.PoolName) == 0 || len(*in.PoolName) > 128 {
			return nil, invalidParam("1 validation error detected: Value '%s' at 'poolName' failed to satisfy constraint: Member must have length between 1 and 128", *in.PoolName)
		}
		p.Pool.Name = *in.PoolName
	}
	p.Pool.poolConfig = in.poolConfig
	p.Pool.LastModifiedDate = protocol.At(s.now())
	return &struct{}{}, putObj(ctx, sc.db, p.Pool.Id, "pool", p.Pool.Id, p)
}

func (s *Service) deleteUserPool(ctx context.Context, in *userPoolIDInput) (*struct{}, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if p.Pool.DeletionProtection == "ACTIVE" {
		return nil, invalidParam("User pool %s can't be deleted while deletion protection is active. Set DeletionProtection to INACTIVE first.", p.Pool.Id)
	}
	for _, q := range []string{
		`DELETE FROM cognito_objects WHERE pool_id = ?`, `DELETE FROM cognito_users WHERE pool_id = ?`,
		`DELETE FROM cognito_tokens WHERE pool_id = ?`, `DELETE FROM cognito_sessions WHERE pool_id = ?`,
		`DELETE FROM cognito_members WHERE pool_id = ?`,
	} {
		if _, err := sc.db.ExecContext(ctx, q, p.Pool.Id); err != nil {
			return nil, err
		}
	}
	s.keys.Delete(p.Pool.Id)
	return &struct{}{}, nil
}

type listUserPoolsInput struct {
	MaxResults int    `json:"MaxResults"`
	NextToken  string `json:"NextToken"`
}

type userPoolDescription struct {
	Id               string        `json:"Id"`
	Name             string        `json:"Name"`
	LambdaConfig     *lambdaConfig `json:"LambdaConfig,omitempty"`
	Status           string        `json:"Status,omitempty"`
	LastModifiedDate protocol.Time `json:"LastModifiedDate"`
	CreationDate     protocol.Time `json:"CreationDate"`
}

type listUserPoolsOutput struct {
	UserPools []userPoolDescription `json:"UserPools"`
	NextToken string                `json:"NextToken,omitempty"`
}

func (s *Service) listUserPools(ctx context.Context, in *listUserPoolsInput) (*listUserPoolsOutput, error) {
	if in.MaxResults < 1 || in.MaxResults > 60 {
		return nil, invalidParam("1 validation error detected: Value '%d' at 'maxResults' failed to satisfy constraint: Member must have value between 1 and 60", in.MaxResults)
	}
	caller := protocol.CallerFrom(ctx)
	db, err := s.dbs.For(caller.Account)
	if err != nil {
		return nil, err
	}
	pools, err := listObjs[poolRecord](ctx, db, "", "pool")
	if err != nil {
		return nil, err
	}
	var all []userPoolDescription
	for _, p := range pools {
		if p.region() == caller.Region {
			all = append(all, userPoolDescription{Id: p.Pool.Id, Name: p.Pool.Name, LambdaConfig: p.Pool.LambdaConfig,
				LastModifiedDate: p.Pool.LastModifiedDate, CreationDate: p.Pool.CreationDate})
		}
	}
	page, next, err := paginate(all, in.MaxResults, in.NextToken)
	return &listUserPoolsOutput{UserPools: page, NextToken: next}, err
}

type tagResourceInput struct {
	ResourceArn string            `json:"ResourceArn"`
	Tags        map[string]string `json:"Tags"`
	TagKeys     []string          `json:"TagKeys"`
}

type listTagsOutput struct {
	Tags map[string]string `json:"Tags"`
}

// poolByARN finds the pool a user pool ARN names.
func (s *Service) poolByARN(ctx context.Context, arn string) (scope, *poolRecord, error) {
	a, err := awslocal.ParseARN(arn)
	if err != nil || a.Service != "cognito-idp" || !strings.HasPrefix(a.Resource, "userpool/") {
		return scope{}, nil, invalidParam("%q isn't a user pool ARN.", arn)
	}
	return s.pool(ctx, strings.TrimPrefix(a.Resource, "userpool/"))
}

func (s *Service) tagResource(ctx context.Context, in *tagResourceInput) (*struct{}, error) {
	sc, p, err := s.poolByARN(ctx, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	if p.Pool.UserPoolTags == nil {
		p.Pool.UserPoolTags = map[string]string{}
	}
	for k, v := range in.Tags {
		p.Pool.UserPoolTags[k] = v
	}
	return &struct{}{}, putObj(ctx, sc.db, p.Pool.Id, "pool", p.Pool.Id, p)
}

func (s *Service) untagResource(ctx context.Context, in *tagResourceInput) (*struct{}, error) {
	sc, p, err := s.poolByARN(ctx, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	for _, k := range in.TagKeys {
		delete(p.Pool.UserPoolTags, k)
	}
	return &struct{}{}, putObj(ctx, sc.db, p.Pool.Id, "pool", p.Pool.Id, p)
}

func (s *Service) listTagsForResource(ctx context.Context, in *tagResourceInput) (*listTagsOutput, error) {
	_, p, err := s.poolByARN(ctx, in.ResourceArn)
	if err != nil {
		return nil, err
	}
	tags := p.Pool.UserPoolTags
	if tags == nil {
		tags = map[string]string{}
	}
	return &listTagsOutput{tags}, nil
}

type mfaConfigInput struct {
	WebAuthnConfiguration         *webAuthnSettings       `json:",omitempty"`
	UserPoolId                    string                  `json:"UserPoolId"`
	SmsMfaConfiguration           *smsMfaConfig           `json:"SmsMfaConfiguration,omitempty"`
	SoftwareTokenMfaConfiguration *softwareTokenMfaConfig `json:"SoftwareTokenMfaConfiguration,omitempty"`
	MfaConfiguration              string                  `json:"MfaConfiguration,omitempty"`
}

type smsMfaConfig struct {
	SmsAuthenticationMessage string          `json:"SmsAuthenticationMessage,omitempty"`
	SmsConfiguration         json.RawMessage `json:"SmsConfiguration,omitempty"`
}

type softwareTokenMfaConfig struct {
	Enabled bool `json:"Enabled"`
}

// mfaState is the pool's MFA settings, which a pool's row keeps beside the
// rest of its configuration.
type mfaState struct {
	WebAuthn *webAuthnSettings `json:",omitempty"`
	Sms      *smsMfaConfig
	Software *softwareTokenMfaConfig
}

func (s *Service) setUserPoolMfaConfig(ctx context.Context, in *mfaConfigInput) (*mfaConfigInput, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	switch in.MfaConfiguration {
	case "", "OFF", "ON", "OPTIONAL":
	default:
		return nil, invalidParam("1 validation error detected: Value '%s' at 'mfaConfiguration' failed to satisfy constraint: Member must satisfy enum value set: [ON, OFF, OPTIONAL]", in.MfaConfiguration)
	}
	if in.MfaConfiguration != "" {
		p.Pool.MfaConfiguration = in.MfaConfiguration
	}
	if in.SmsMfaConfiguration != nil && in.SmsMfaConfiguration.SmsAuthenticationMessage != "" {
		p.Pool.SmsAuthenticationMessage = in.SmsMfaConfiguration.SmsAuthenticationMessage
	}
	if in.SmsMfaConfiguration != nil && len(in.SmsMfaConfiguration.SmsConfiguration) > 0 {
		p.Pool.SmsConfiguration = in.SmsMfaConfiguration.SmsConfiguration
	}
	state, err := getObj[mfaState](ctx, sc.db, p.Pool.Id, "mfa", p.Pool.Id)
	if err != nil {
		return nil, err
	}
	if state == nil {
		state = &mfaState{}
	}
	if in.SmsMfaConfiguration != nil {
		state.Sms = in.SmsMfaConfiguration
	}
	if in.SoftwareTokenMfaConfiguration != nil {
		state.Software = in.SoftwareTokenMfaConfiguration
	}
	if in.WebAuthnConfiguration != nil {
		state.WebAuthn = in.WebAuthnConfiguration
	}
	if err := putObj(ctx, sc.db, p.Pool.Id, "mfa", p.Pool.Id, state); err != nil {
		return nil, err
	}
	if err := putObj(ctx, sc.db, p.Pool.Id, "pool", p.Pool.Id, p); err != nil {
		return nil, err
	}
	return s.getUserPoolMfaConfig(ctx, &userPoolIDInput{in.UserPoolId})
}

func (s *Service) getUserPoolMfaConfig(ctx context.Context, in *userPoolIDInput) (*mfaConfigInput, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	st, err := getObj[mfaState](ctx, sc.db, p.Pool.Id, "mfa", p.Pool.Id)
	if err != nil {
		return nil, err
	}
	out := &mfaConfigInput{MfaConfiguration: p.mfa()}
	if st != nil {
		out.SoftwareTokenMfaConfiguration = st.Software
		out.SmsMfaConfiguration = st.Sms
		out.WebAuthnConfiguration = st.WebAuthn
	}
	if out.SmsMfaConfiguration == nil && (p.Pool.SmsAuthenticationMessage != "" || len(p.Pool.SmsConfiguration) > 0) {
		out.SmsMfaConfiguration = &smsMfaConfig{p.Pool.SmsAuthenticationMessage, p.Pool.SmsConfiguration}
	}
	out.UserPoolId = ""
	return out, nil
}

func (s *Service) registerPools() {
	protocol.Register(s.table, "CreateUserPool", s.createUserPool)
	protocol.Register(s.table, "DescribeUserPool", s.describeUserPool)
	protocol.Register(s.table, "UpdateUserPool", s.updateUserPool)
	protocol.Register(s.table, "DeleteUserPool", s.deleteUserPool)
	protocol.Register(s.table, "ListUserPools", s.listUserPools)
	protocol.Register(s.table, "TagResource", s.tagResource)
	protocol.Register(s.table, "UntagResource", s.untagResource)
	protocol.Register(s.table, "ListTagsForResource", s.listTagsForResource)
	protocol.Register(s.table, "SetUserPoolMfaConfig", s.setUserPoolMfaConfig)
	protocol.Register(s.table, "GetUserPoolMfaConfig", s.getUserPoolMfaConfig)
}
