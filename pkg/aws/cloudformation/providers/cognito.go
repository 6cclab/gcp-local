package providers

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/6cclab/stackyard/pkg/aws/protocol"
)

const cognitoIDP = "cognito-idp"
const cognitoIdentity = "cognito-identity"

func cognitoObject(member string) func(Object, Object) Object {
	return func(out, _ Object) Object {
		v, _ := out[member].(Object)
		return v
	}
}

func userPool() Provider {
	const settings = "AccountRecoverySetting AdminCreateUserConfig AutoVerifiedAttributes DeletionProtection DeviceConfiguration EmailConfiguration EmailVerificationMessage EmailVerificationSubject LambdaConfig MfaConfiguration Policies SmsAuthenticationMessage SmsConfiguration SmsVerificationMessage UserAttributeUpdateSettings UserPoolAddOns UserPoolTier VerificationMessageTemplate"
	o := operation{service: cognitoIDP, create: "CreateUserPool", read: "DescribeUserPool", update: "UpdateUserPool", remove: "DeleteUserPool", name: "UserPoolName",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, settings+" AliasAttributes Schema UsernameAttributes UsernameConfiguration")
			in["PoolName"] = name
			if explicit := str(p, "UserPoolName"); explicit != "" {
				in["PoolName"] = explicit
			}
			in["UserPoolTags"] = tags(p["UserPoolTags"])
			return in
		},
		target: func(s State, _ Object) Object { return Object{"UserPoolId": s.Ref} },
		result: func(ctx context.Context, name string, _, out Object) State {
			id := str(out, "UserPool.Id")
			provider := "cognito-idp." + protocol.CallerFrom(ctx).Region + ".amazonaws.com/" + id
			return state(name, id, Object{"Arn": nested(out, "UserPool.Arn"), "ProviderName": provider, "ProviderURL": "https://" + provider, "UserPoolId": id})
		},
		readResult: cognitoObject("UserPool"),
	}
	p := o.provider()
	p.ReplaceOn = nil

	configureMFA := func(ctx context.Context, c Client, s State, old, next Object) error {
		if equal(old["EnabledMfas"], next["EnabledMfas"]) && equal(old["SmsConfiguration"], next["SmsConfiguration"]) && equal(old["SmsAuthenticationMessage"], next["SmsAuthenticationMessage"]) {
			return nil
		}
		mfas, _ := next["EnabledMfas"].([]any)
		in := Object{"UserPoolId": s.Ref, "SoftwareTokenMfaConfiguration": Object{"Enabled": slices.Contains(mfas, any("SOFTWARE_TOKEN_MFA"))}}
		if slices.Contains(mfas, any("SMS_MFA")) {
			in["SmsMfaConfiguration"] = pick(next, "SmsAuthenticationMessage SmsConfiguration")
		}
		_, err := c.Call(ctx, cognitoIDP, "SetUserPoolMfaConfig", in)
		return err
	}
	create, update := p.Create, p.Update
	p.Create = func(ctx context.Context, c Client, name string, props Object) (State, error) {
		s, err := create(ctx, c, name, props)
		if err != nil {
			return s, err
		}
		return s, configureMFA(ctx, c, s, nil, props)
	}
	p.Update = func(ctx context.Context, c Client, s State, old, next Object) (State, error) {
		for _, field := range []string{"AliasAttributes", "Schema", "UsernameAttributes", "UsernameConfiguration"} {
			if !equal(old[field], next[field]) {
				return s, fmt.Errorf("aws-local supports setting %s only when creating a Cognito user pool", field)
			}
		}
		s, err := update(ctx, c, s, old, next)
		if err != nil {
			return s, err
		}
		return s, configureMFA(ctx, c, s, old, next)
	}
	return p
}

func userPoolClient() Provider {
	const fields = "AccessTokenValidity AllowedOAuthFlows AllowedOAuthFlowsUserPoolClient AllowedOAuthScopes AnalyticsConfiguration AuthSessionValidity CallbackURLs DefaultRedirectURI EnablePropagateAdditionalUserContextData EnableTokenRevocation ExplicitAuthFlows GenerateSecret IdTokenValidity LogoutURLs PreventUserExistenceErrors ReadAttributes RefreshTokenValidity SupportedIdentityProviders TokenValidityUnits UserPoolId WriteAttributes"
	target := func(s State, p Object) Object { return Object{"UserPoolId": p["UserPoolId"], "ClientId": s.Ref} }
	build := func(_ context.Context, name string, p Object) Object {
		in := pick(p, fields+" ClientName")
		if str(in, "ClientName") == "" {
			in["ClientName"] = name
		}
		return in
	}
	result := func(_ context.Context, name string, _, out Object) State {
		id := str(out, "UserPoolClient.ClientId")
		return state(name, id, Object{"ClientId": id, "Name": nested(out, "UserPoolClient.ClientName"), "ClientSecret": str(out, "UserPoolClient.ClientSecret")})
	}
	p := operation{service: cognitoIDP, create: "CreateUserPoolClient", read: "DescribeUserPoolClient", remove: "DeleteUserPoolClient",
		build: build, target: target, result: result, readResult: cognitoObject("UserPoolClient"),
	}.provider()
	p.ReplaceOn = []string{"GenerateSecret", "UserPoolId"}
	p.Update = func(ctx context.Context, c Client, s State, _, next Object) (State, error) {
		in := build(ctx, s.Name, next)
		delete(in, "GenerateSecret")
		maps.Copy(in, target(s, next))
		out, err := c.Call(ctx, cognitoIDP, "UpdateUserPoolClient", in)
		if err != nil {
			return s, err
		}
		return result(ctx, s.Name, next, out), nil
	}
	return p
}

func userPoolDomain() Provider {
	p := operation{service: cognitoIDP, create: "CreateUserPoolDomain", read: "DescribeUserPoolDomain", update: "UpdateUserPoolDomain", remove: "DeleteUserPoolDomain",
		name: "Domain", fields: "UserPoolId CustomDomainConfig ManagedLoginVersion",
		target: func(s State, p Object) Object { return Object{"Domain": s.Ref, "UserPoolId": p["UserPoolId"]} },
		result: func(ctx context.Context, name string, _, out Object) State {
			distribution := str(out, "CloudFrontDomain")
			if distribution == "" {
				distribution = name + ".auth." + protocol.CallerFrom(ctx).Region + ".amazoncognito.com"
			}
			return state(name, name, Object{"CloudFrontDistribution": distribution})
		},
		readResult: cognitoObject("DomainDescription"),
	}.provider()
	p.ReplaceOn = []string{"Domain", "UserPoolId"}
	return p
}

func userPoolGroup() Provider {
	p := operation{service: cognitoIDP, create: "CreateGroup", read: "GetGroup", update: "UpdateGroup", remove: "DeleteGroup",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "UserPoolId GroupName Description Precedence RoleArn")
			if str(in, "GroupName") == "" {
				in["GroupName"] = name
			}
			return in
		},
		result: func(_ context.Context, _ string, _, out Object) State {
			name := str(out, "Group.GroupName")
			return state(name, name, nil)
		},
		target:     func(s State, p Object) Object { return Object{"GroupName": s.Ref, "UserPoolId": p["UserPoolId"]} },
		readResult: cognitoObject("Group"),
	}.provider()
	p.ReplaceOn = []string{"GroupName", "UserPoolId"}
	return p
}

func userPoolResourceServer() Provider {
	p := operation{service: cognitoIDP, create: "CreateResourceServer", read: "DescribeResourceServer", update: "UpdateResourceServer", remove: "DeleteResourceServer",
		name: "Identifier", fields: "UserPoolId Name Scopes",
		target:     func(s State, p Object) Object { return Object{"Identifier": s.Ref, "UserPoolId": p["UserPoolId"]} },
		readResult: cognitoObject("ResourceServer"),
	}.provider()
	p.ReplaceOn = []string{"Identifier", "UserPoolId"}
	return p
}

func identityPool() Provider {
	p := operation{service: cognitoIdentity, create: "CreateIdentityPool", read: "DescribeIdentityPool", remove: "DeleteIdentityPool",
		name: "IdentityPoolName",
		build: func(_ context.Context, name string, p Object) Object {
			in := pick(p, "AllowClassicFlow AllowUnauthenticatedIdentities CognitoIdentityProviders DeveloperProviderName OpenIdConnectProviderARNs SamlProviderARNs SupportedLoginProviders")
			in["IdentityPoolName"] = name
			in["IdentityPoolTags"] = tags(p["IdentityPoolTags"])
			return in
		},
		target: func(s State, _ Object) Object { return Object{"IdentityPoolId": s.Ref} },
		result: identityPoolState,
	}.provider()
	p.Update = func(ctx context.Context, c Client, s State, _, next Object) (State, error) {
		in := pick(next, "AllowClassicFlow AllowUnauthenticatedIdentities CognitoIdentityProviders DeveloperProviderName OpenIdConnectProviderARNs SamlProviderARNs SupportedLoginProviders")
		in["IdentityPoolId"] = s.Ref
		in["IdentityPoolName"] = p.Name(next, s.Name)
		in["IdentityPoolTags"] = tags(next["IdentityPoolTags"])
		out, err := c.Call(ctx, cognitoIdentity, "UpdateIdentityPool", in)
		if err != nil {
			return s, err
		}
		return identityPoolState(ctx, s.Name, next, out), nil
	}
	return p
}

func identityPoolState(_ context.Context, name string, _, out Object) State {
	id := str(out, "IdentityPoolId")
	return state(name, id, Object{"Id": id, "Name": out["IdentityPoolName"]})
}

func identityPoolRoleAttachment() Provider {
	p := operation{service: cognitoIdentity, create: "SetIdentityPoolRoles", read: "GetIdentityPoolRoles", update: "SetIdentityPoolRoles", remove: "SetIdentityPoolRoles",
		build: func(_ context.Context, _ string, p Object) Object {
			in := pick(p, "IdentityPoolId Roles")
			if mappings, ok := p["RoleMappings"].(Object); ok {
				roles := Object{}
				for key, value := range mappings {
					mapping, _ := value.(Object)
					if provider := str(mapping, "IdentityProvider"); provider != "" {
						key = provider
					}
					roles[key] = pick(mapping, "Type AmbiguousRoleResolution RulesConfiguration")
				}
				in["RoleMappings"] = roles
			}
			return in
		},
		target: func(s State, _ Object) Object { return Object{"IdentityPoolId": s.Ref} },
		result: func(_ context.Context, name string, p, _ Object) State {
			id := str(p, "IdentityPoolId")
			return state(name, id, Object{"Id": id})
		},
	}.provider()
	p.ReplaceOn = []string{"IdentityPoolId"}
	return p
}
