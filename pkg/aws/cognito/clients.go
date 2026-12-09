package cognito

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

type tokenUnits struct {
	AccessToken  string `json:"AccessToken,omitempty"`
	IdToken      string `json:"IdToken,omitempty"`
	RefreshToken string `json:"RefreshToken,omitempty"`
}

// clientSettings are what CreateUserPoolClient and UpdateUserPoolClient set.
type clientSettings struct {
	ClientName                               string          `json:"ClientName"`
	RefreshTokenValidity                     int             `json:"RefreshTokenValidity,omitempty"`
	AccessTokenValidity                      int             `json:"AccessTokenValidity,omitempty"`
	IdTokenValidity                          int             `json:"IdTokenValidity,omitempty"`
	TokenValidityUnits                       *tokenUnits     `json:"TokenValidityUnits,omitempty"`
	ReadAttributes                           []string        `json:"ReadAttributes,omitempty"`
	WriteAttributes                          []string        `json:"WriteAttributes,omitempty"`
	ExplicitAuthFlows                        []string        `json:"ExplicitAuthFlows,omitempty"`
	SupportedIdentityProviders               []string        `json:"SupportedIdentityProviders,omitempty"`
	CallbackURLs                             []string        `json:"CallbackURLs,omitempty"`
	LogoutURLs                               []string        `json:"LogoutURLs,omitempty"`
	DefaultRedirectURI                       string          `json:"DefaultRedirectURI,omitempty"`
	AllowedOAuthFlows                        []string        `json:"AllowedOAuthFlows,omitempty"`
	AllowedOAuthScopes                       []string        `json:"AllowedOAuthScopes,omitempty"`
	AllowedOAuthFlowsUserPoolClient          bool            `json:"AllowedOAuthFlowsUserPoolClient"`
	AnalyticsConfiguration                   json.RawMessage `json:"AnalyticsConfiguration,omitempty"`
	PreventUserExistenceErrors               string          `json:"PreventUserExistenceErrors,omitempty"`
	EnableTokenRevocation                    *bool           `json:"EnableTokenRevocation,omitempty"`
	EnablePropagateAdditionalUserContextData bool            `json:"EnablePropagateAdditionalUserContextData"`
	AuthSessionValidity                      int             `json:"AuthSessionValidity,omitempty"`
}

type userPoolClient struct {
	UserPoolId string `json:"UserPoolId"`
	ClientId   string `json:"ClientId"`
	// ClientSecret is empty for a client without one.
	ClientSecret     string        `json:"ClientSecret,omitempty"`
	LastModifiedDate protocol.Time `json:"LastModifiedDate"`
	CreationDate     protocol.Time `json:"CreationDate"`
	clientSettings
}

var allowedFlows = []string{"ADMIN_NO_SRP_AUTH", "CUSTOM_AUTH_FLOW_ONLY", "USER_PASSWORD_AUTH",
	"ALLOW_ADMIN_USER_PASSWORD_AUTH", "ALLOW_CUSTOM_AUTH", "ALLOW_USER_PASSWORD_AUTH", "ALLOW_USER_SRP_AUTH",
	"ALLOW_REFRESH_TOKEN_AUTH", "ALLOW_USER_AUTH"}

func (c *clientSettings) validate() error {
	for _, f := range c.ExplicitAuthFlows {
		if !slices.Contains(allowedFlows, f) {
			return invalidParam("1 validation error detected: Value '[%s]' at 'explicitAuthFlows' failed to satisfy constraint: Member must satisfy enum value set: %v", f, allowedFlows)
		}
	}
	for _, f := range c.AllowedOAuthFlows {
		if !slices.Contains([]string{"code", "implicit", "client_credentials"}, f) {
			return invalidParam("1 validation error detected: Value '[%s]' at 'allowedOAuthFlows' failed to satisfy constraint: Member must satisfy enum value set: [implicit, client_credentials, code]", f)
		}
	}
	switch c.PreventUserExistenceErrors {
	case "", "ENABLED", "LEGACY":
	default:
		return invalidParam("1 validation error detected: Value '%s' at 'preventUserExistenceErrors' failed to satisfy constraint: Member must satisfy enum value set: [ENABLED, LEGACY]", c.PreventUserExistenceErrors)
	}
	return nil
}

// defaults fills what Cognito reports for settings left out.
func (c *clientSettings) defaults() {
	if c.RefreshTokenValidity == 0 {
		c.RefreshTokenValidity = 30
	}
	if len(c.ExplicitAuthFlows) == 0 {
		c.ExplicitAuthFlows = []string{"ALLOW_CUSTOM_AUTH", "ALLOW_USER_SRP_AUTH", "ALLOW_REFRESH_TOKEN_AUTH"}
	}
	if c.PreventUserExistenceErrors == "" {
		c.PreventUserExistenceErrors = "LEGACY"
	}
	if c.EnableTokenRevocation == nil {
		c.EnableTokenRevocation = pbool(true)
	}
	if c.AuthSessionValidity == 0 {
		c.AuthSessionValidity = 3
	}
}

// validity is a token lifetime from a client's setting, its unit and the
// default Cognito uses when the setting is left out.
func validity(n int, unit string, def time.Duration) time.Duration {
	if n == 0 {
		return def
	}
	switch unit {
	case "seconds":
		return time.Duration(n) * time.Second
	case "minutes":
		return time.Duration(n) * time.Minute
	case "days":
		return time.Duration(n) * 24 * time.Hour
	}
	return time.Duration(n) * time.Hour
}

func (c *userPoolClient) unit(pick func(*tokenUnits) string) string {
	if c.TokenValidityUnits == nil {
		return ""
	}
	return pick(c.TokenValidityUnits)
}

func (c *userPoolClient) accessTTL() time.Duration {
	return validity(c.AccessTokenValidity, c.unit(func(u *tokenUnits) string { return u.AccessToken }), time.Hour)
}

func (c *userPoolClient) idTTL() time.Duration {
	return validity(c.IdTokenValidity, c.unit(func(u *tokenUnits) string { return u.IdToken }), time.Hour)
}

func (c *userPoolClient) refreshTTL() time.Duration {
	u := c.unit(func(u *tokenUnits) string { return u.RefreshToken })
	if u == "" {
		u = "days"
	}
	return validity(c.RefreshTokenValidity, u, 30*24*time.Hour)
}

// flowAllowed reports whether an auth flow is on for the client. Clients
// that list only the legacy flow names get the legacy rules.
func (c *userPoolClient) flowAllowed(flow string) bool {
	has := func(names ...string) bool {
		for _, n := range names {
			if slices.Contains(c.ExplicitAuthFlows, n) {
				return true
			}
		}
		return false
	}
	switch flow {
	case "USER_AUTH":
		return has("ALLOW_USER_AUTH")
	case "USER_PASSWORD_AUTH":
		return has("ALLOW_USER_PASSWORD_AUTH", "USER_PASSWORD_AUTH")
	case "ADMIN_USER_PASSWORD_AUTH":
		return has("ALLOW_ADMIN_USER_PASSWORD_AUTH", "ADMIN_NO_SRP_AUTH")
	case "USER_SRP_AUTH":
		return has("ALLOW_USER_SRP_AUTH") || !has("CUSTOM_AUTH_FLOW_ONLY") && !slices.ContainsFunc(c.ExplicitAuthFlows, isAllowFlow)
	case "CUSTOM_AUTH":
		return has("ALLOW_CUSTOM_AUTH", "CUSTOM_AUTH_FLOW_ONLY")
	case "REFRESH_TOKEN_AUTH":
		return has("ALLOW_REFRESH_TOKEN_AUTH") || !slices.ContainsFunc(c.ExplicitAuthFlows, isAllowFlow)
	}
	return false
}

func isAllowFlow(f string) bool { return len(f) > 6 && f[:6] == "ALLOW_" }

func (c *userPoolClient) preventExistence() bool { return c.PreventUserExistenceErrors == "ENABLED" }

type createClientInput struct {
	UserPoolId     string `json:"UserPoolId"`
	GenerateSecret bool   `json:"GenerateSecret"`
	clientSettings
}

type clientOutput struct {
	UserPoolClient *userPoolClient `json:"UserPoolClient"`
}

func (s *Service) createUserPoolClient(ctx context.Context, in *createClientInput) (*clientOutput, error) {
	sc, p, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if in.ClientName == "" {
		return nil, invalidParam("1 validation error detected: Value '' at 'clientName' failed to satisfy constraint: Member must have length greater than or equal to 1")
	}
	if err := in.clientSettings.validate(); err != nil {
		return nil, err
	}
	now := protocol.At(s.now())
	c := &userPoolClient{UserPoolId: p.Pool.Id, ClientId: s.randString(idChars, 26), clientSettings: in.clientSettings,
		CreationDate: now, LastModifiedDate: now}
	if in.GenerateSecret {
		c.ClientSecret = s.randString(idChars, 51)
	}
	c.clientSettings.defaults()
	if err := putObj(ctx, sc.db, p.Pool.Id, "client", c.ClientId, c); err != nil {
		return nil, err
	}
	return &clientOutput{c}, nil
}

type clientIDInput struct {
	UserPoolId string `json:"UserPoolId"`
	ClientId   string `json:"ClientId"`
}

func (s *Service) describeUserPoolClient(ctx context.Context, in *clientIDInput) (*clientOutput, error) {
	_, _, c, err := s.poolAndClient(ctx, in.UserPoolId, in.ClientId)
	if err != nil {
		return nil, err
	}
	return &clientOutput{c}, nil
}

type updateClientInput struct {
	UserPoolId string `json:"UserPoolId"`
	ClientId   string `json:"ClientId"`
	clientSettings
}

// updateUserPoolClient replaces the client's settings; anything left out
// returns to its default.
func (s *Service) updateUserPoolClient(ctx context.Context, in *updateClientInput) (*clientOutput, error) {
	sc, _, c, err := s.poolAndClient(ctx, in.UserPoolId, in.ClientId)
	if err != nil {
		return nil, err
	}
	if err := in.clientSettings.validate(); err != nil {
		return nil, err
	}
	if in.ClientName == "" {
		in.ClientName = c.ClientName
	}
	c.clientSettings = in.clientSettings
	c.clientSettings.defaults()
	c.LastModifiedDate = protocol.At(s.now())
	if err := putObj(ctx, sc.db, in.UserPoolId, "client", c.ClientId, c); err != nil {
		return nil, err
	}
	return &clientOutput{c}, nil
}

func (s *Service) deleteUserPoolClient(ctx context.Context, in *clientIDInput) (*struct{}, error) {
	sc, _, c, err := s.poolAndClient(ctx, in.UserPoolId, in.ClientId)
	if err != nil {
		return nil, err
	}
	if _, err := sc.db.ExecContext(ctx, `DELETE FROM cognito_tokens WHERE pool_id = ? AND client_id = ?`, in.UserPoolId, c.ClientId); err != nil {
		return nil, err
	}
	return &struct{}{}, delObj(ctx, sc.db, in.UserPoolId, "client", c.ClientId)
}

type listPageInput struct {
	UserPoolId string `json:"UserPoolId"`
	MaxResults int    `json:"MaxResults"`
	NextToken  string `json:"NextToken"`
}

type clientDescription struct {
	ClientId   string `json:"ClientId"`
	UserPoolId string `json:"UserPoolId"`
	ClientName string `json:"ClientName"`
}

type listClientsOutput struct {
	UserPoolClients []clientDescription `json:"UserPoolClients"`
	NextToken       string              `json:"NextToken,omitempty"`
}

func (s *Service) listUserPoolClients(ctx context.Context, in *listPageInput) (*listClientsOutput, error) {
	sc, _, err := s.pool(ctx, in.UserPoolId)
	if err != nil {
		return nil, err
	}
	if in.MaxResults < 1 || in.MaxResults > 60 {
		return nil, invalidParam("1 validation error detected: Value '%d' at 'maxResults' failed to satisfy constraint: Member must have value between 1 and 60", in.MaxResults)
	}
	all, err := listObjs[userPoolClient](ctx, sc.db, in.UserPoolId, "client")
	if err != nil {
		return nil, err
	}
	var out []clientDescription
	for _, c := range all {
		out = append(out, clientDescription{c.ClientId, c.UserPoolId, c.ClientName})
	}
	page, next, err := paginate(out, in.MaxResults, in.NextToken)
	return &listClientsOutput{page, next}, err
}

func (s *Service) registerClients() {
	protocol.Register(s.table, "CreateUserPoolClient", s.createUserPoolClient)
	protocol.Register(s.table, "DescribeUserPoolClient", s.describeUserPoolClient)
	protocol.Register(s.table, "UpdateUserPoolClient", s.updateUserPoolClient)
	protocol.Register(s.table, "DeleteUserPoolClient", s.deleteUserPoolClient)
	protocol.Register(s.table, "ListUserPoolClients", s.listUserPoolClients)
}
