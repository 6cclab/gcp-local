// Code generated from the AWS ELBv2 Smithy model (2015-12-01), Apache-2.0. DO NOT EDIT.

package elbv2

import "github.com/6cclab/stackyard/pkg/aws/protocol"

type Action struct {
	Type                      *string                          `json:"Type,omitempty"`
	TargetGroupArn            *string                          `json:"TargetGroupArn,omitempty"`
	AuthenticateOidcConfig    *AuthenticateOidcActionConfig    `json:"AuthenticateOidcConfig,omitempty"`
	AuthenticateCognitoConfig *AuthenticateCognitoActionConfig `json:"AuthenticateCognitoConfig,omitempty"`
	Order                     *int                             `json:"Order,omitempty"`
	RedirectConfig            *RedirectActionConfig            `json:"RedirectConfig,omitempty"`
	FixedResponseConfig       *FixedResponseActionConfig       `json:"FixedResponseConfig,omitempty"`
	ForwardConfig             *ForwardActionConfig             `json:"ForwardConfig,omitempty"`
	JwtValidationConfig       *JwtValidationActionConfig       `json:"JwtValidationConfig,omitempty"`
}

type AddListenerCertificatesInput struct {
	ListenerArn  *string       `json:"ListenerArn,omitempty"`
	Certificates []Certificate `json:"Certificates,omitempty"`
}

type AddListenerCertificatesOutput struct {
	Certificates []Certificate `json:"Certificates,omitempty"`
}

type AddTagsInput struct {
	ResourceArns []string `json:"ResourceArns,omitempty"`
	Tags         []Tag    `json:"Tags,omitempty"`
}

type AddTagsOutput struct {
}

type AdministrativeOverride struct {
	State       *string `json:"State,omitempty"`
	Reason      *string `json:"Reason,omitempty"`
	Description *string `json:"Description,omitempty"`
}

type AnomalyDetection struct {
	Result             *string `json:"Result,omitempty"`
	MitigationInEffect *string `json:"MitigationInEffect,omitempty"`
}

type AuthenticateCognitoActionConfig struct {
	UserPoolArn                      *string           `json:"UserPoolArn,omitempty"`
	UserPoolClientId                 *string           `json:"UserPoolClientId,omitempty"`
	UserPoolDomain                   *string           `json:"UserPoolDomain,omitempty"`
	SessionCookieName                *string           `json:"SessionCookieName,omitempty"`
	Scope                            *string           `json:"Scope,omitempty"`
	SessionTimeout                   *int64            `json:"SessionTimeout,omitempty"`
	AuthenticationRequestExtraParams map[string]string `json:"AuthenticationRequestExtraParams,omitempty"`
	OnUnauthenticatedRequest         *string           `json:"OnUnauthenticatedRequest,omitempty"`
}

type AuthenticateOidcActionConfig struct {
	Issuer                           *string           `json:"Issuer,omitempty"`
	AuthorizationEndpoint            *string           `json:"AuthorizationEndpoint,omitempty"`
	TokenEndpoint                    *string           `json:"TokenEndpoint,omitempty"`
	UserInfoEndpoint                 *string           `json:"UserInfoEndpoint,omitempty"`
	ClientId                         *string           `json:"ClientId,omitempty"`
	ClientSecret                     *string           `json:"ClientSecret,omitempty"`
	SessionCookieName                *string           `json:"SessionCookieName,omitempty"`
	Scope                            *string           `json:"Scope,omitempty"`
	SessionTimeout                   *int64            `json:"SessionTimeout,omitempty"`
	AuthenticationRequestExtraParams map[string]string `json:"AuthenticationRequestExtraParams,omitempty"`
	OnUnauthenticatedRequest         *string           `json:"OnUnauthenticatedRequest,omitempty"`
	UseExistingClientSecret          *bool             `json:"UseExistingClientSecret,omitempty"`
}

type AvailabilityZone struct {
	ZoneName              *string               `json:"ZoneName,omitempty"`
	SubnetId              *string               `json:"SubnetId,omitempty"`
	OutpostId             *string               `json:"OutpostId,omitempty"`
	LoadBalancerAddresses []LoadBalancerAddress `json:"LoadBalancerAddresses,omitempty"`
	SourceNatIpv6Prefixes []string              `json:"SourceNatIpv6Prefixes,omitempty"`
}

type Certificate struct {
	CertificateArn *string `json:"CertificateArn,omitempty"`
	IsDefault      *bool   `json:"IsDefault,omitempty"`
}

type CreateListenerInput struct {
	LoadBalancerArn      *string                         `json:"LoadBalancerArn,omitempty"`
	Protocol             *string                         `json:"Protocol,omitempty"`
	Port                 *int                            `json:"Port,omitempty"`
	SslPolicy            *string                         `json:"SslPolicy,omitempty"`
	Certificates         []Certificate                   `json:"Certificates,omitempty"`
	DefaultActions       []Action                        `json:"DefaultActions,omitempty"`
	AlpnPolicy           []string                        `json:"AlpnPolicy,omitempty"`
	Tags                 []Tag                           `json:"Tags,omitempty"`
	MutualAuthentication *MutualAuthenticationAttributes `json:"MutualAuthentication,omitempty"`
}

type CreateListenerOutput struct {
	Listeners []Listener `json:"Listeners,omitempty"`
}

type CreateLoadBalancerInput struct {
	Name                         *string         `json:"Name,omitempty"`
	Subnets                      []string        `json:"Subnets,omitempty"`
	SubnetMappings               []SubnetMapping `json:"SubnetMappings,omitempty"`
	SecurityGroups               []string        `json:"SecurityGroups,omitempty"`
	Scheme                       *string         `json:"Scheme,omitempty"`
	Tags                         []Tag           `json:"Tags,omitempty"`
	Type                         *string         `json:"Type,omitempty"`
	IpAddressType                *string         `json:"IpAddressType,omitempty"`
	CustomerOwnedIpv4Pool        *string         `json:"CustomerOwnedIpv4Pool,omitempty"`
	EnablePrefixForIpv6SourceNat *string         `json:"EnablePrefixForIpv6SourceNat,omitempty"`
	IpamPools                    *IpamPools      `json:"IpamPools,omitempty"`
}

type CreateLoadBalancerOutput struct {
	LoadBalancers []LoadBalancer `json:"LoadBalancers,omitempty"`
}

type CreateRuleInput struct {
	ListenerArn *string         `json:"ListenerArn,omitempty"`
	Conditions  []RuleCondition `json:"Conditions,omitempty"`
	Priority    *int            `json:"Priority,omitempty"`
	Actions     []Action        `json:"Actions,omitempty"`
	Tags        []Tag           `json:"Tags,omitempty"`
	Transforms  []RuleTransform `json:"Transforms,omitempty"`
}

type CreateRuleOutput struct {
	Rules []Rule `json:"Rules,omitempty"`
}

type CreateTargetGroupInput struct {
	Name                       *string  `json:"Name,omitempty"`
	Protocol                   *string  `json:"Protocol,omitempty"`
	ProtocolVersion            *string  `json:"ProtocolVersion,omitempty"`
	Port                       *int     `json:"Port,omitempty"`
	VpcId                      *string  `json:"VpcId,omitempty"`
	HealthCheckProtocol        *string  `json:"HealthCheckProtocol,omitempty"`
	HealthCheckPort            *string  `json:"HealthCheckPort,omitempty"`
	HealthCheckEnabled         *bool    `json:"HealthCheckEnabled,omitempty"`
	HealthCheckPath            *string  `json:"HealthCheckPath,omitempty"`
	HealthCheckIntervalSeconds *int     `json:"HealthCheckIntervalSeconds,omitempty"`
	HealthCheckTimeoutSeconds  *int     `json:"HealthCheckTimeoutSeconds,omitempty"`
	HealthyThresholdCount      *int     `json:"HealthyThresholdCount,omitempty"`
	UnhealthyThresholdCount    *int     `json:"UnhealthyThresholdCount,omitempty"`
	Matcher                    *Matcher `json:"Matcher,omitempty"`
	TargetType                 *string  `json:"TargetType,omitempty"`
	Tags                       []Tag    `json:"Tags,omitempty"`
	IpAddressType              *string  `json:"IpAddressType,omitempty"`
	TargetControlPort          *int     `json:"TargetControlPort,omitempty"`
}

type CreateTargetGroupOutput struct {
	TargetGroups []TargetGroup `json:"TargetGroups,omitempty"`
}

type CreateTrustStoreInput struct {
	Name                                *string `json:"Name,omitempty"`
	CaCertificatesBundleS3Bucket        *string `json:"CaCertificatesBundleS3Bucket,omitempty"`
	CaCertificatesBundleS3Key           *string `json:"CaCertificatesBundleS3Key,omitempty"`
	CaCertificatesBundleS3ObjectVersion *string `json:"CaCertificatesBundleS3ObjectVersion,omitempty"`
	Tags                                []Tag   `json:"Tags,omitempty"`
}

type CreateTrustStoreOutput struct {
	TrustStores []TrustStore `json:"TrustStores,omitempty"`
}

type DeleteListenerInput struct {
	ListenerArn *string `json:"ListenerArn,omitempty"`
}

type DeleteListenerOutput struct {
}

type DeleteLoadBalancerInput struct {
	LoadBalancerArn *string `json:"LoadBalancerArn,omitempty"`
}

type DeleteLoadBalancerOutput struct {
}

type DeleteRuleInput struct {
	RuleArn *string `json:"RuleArn,omitempty"`
}

type DeleteRuleOutput struct {
}

type DeleteTargetGroupInput struct {
	TargetGroupArn *string `json:"TargetGroupArn,omitempty"`
}

type DeleteTargetGroupOutput struct {
}

type DeleteTrustStoreInput struct {
	TrustStoreArn *string `json:"TrustStoreArn,omitempty"`
}

type DeleteTrustStoreOutput struct {
}

type DeregisterTargetsInput struct {
	TargetGroupArn *string             `json:"TargetGroupArn,omitempty"`
	Targets        []TargetDescription `json:"Targets,omitempty"`
}

type DeregisterTargetsOutput struct {
}

type DescribeListenerAttributesInput struct {
	ListenerArn *string `json:"ListenerArn,omitempty"`
}

type DescribeListenerAttributesOutput struct {
	Attributes []ListenerAttribute `json:"Attributes,omitempty"`
}

type DescribeListenerCertificatesInput struct {
	ListenerArn *string `json:"ListenerArn,omitempty"`
	Marker      *string `json:"Marker,omitempty"`
	PageSize    *int    `json:"PageSize,omitempty"`
}

type DescribeListenerCertificatesOutput struct {
	Certificates []Certificate `json:"Certificates,omitempty"`
	NextMarker   *string       `json:"NextMarker,omitempty"`
}

type DescribeListenersInput struct {
	LoadBalancerArn *string  `json:"LoadBalancerArn,omitempty"`
	ListenerArns    []string `json:"ListenerArns,omitempty"`
	Marker          *string  `json:"Marker,omitempty"`
	PageSize        *int     `json:"PageSize,omitempty"`
}

type DescribeListenersOutput struct {
	Listeners  []Listener `json:"Listeners,omitempty"`
	NextMarker *string    `json:"NextMarker,omitempty"`
}

type DescribeLoadBalancerAttributesInput struct {
	LoadBalancerArn *string `json:"LoadBalancerArn,omitempty"`
}

type DescribeLoadBalancerAttributesOutput struct {
	Attributes []LoadBalancerAttribute `json:"Attributes,omitempty"`
}

type DescribeLoadBalancersInput struct {
	LoadBalancerArns []string `json:"LoadBalancerArns,omitempty"`
	Names            []string `json:"Names,omitempty"`
	Marker           *string  `json:"Marker,omitempty"`
	PageSize         *int     `json:"PageSize,omitempty"`
}

type DescribeLoadBalancersOutput struct {
	LoadBalancers []LoadBalancer `json:"LoadBalancers,omitempty"`
	NextMarker    *string        `json:"NextMarker,omitempty"`
}

type DescribeRulesInput struct {
	ListenerArn *string  `json:"ListenerArn,omitempty"`
	RuleArns    []string `json:"RuleArns,omitempty"`
	Marker      *string  `json:"Marker,omitempty"`
	PageSize    *int     `json:"PageSize,omitempty"`
}

type DescribeRulesOutput struct {
	Rules      []Rule  `json:"Rules,omitempty"`
	NextMarker *string `json:"NextMarker,omitempty"`
}

type DescribeTagsInput struct {
	ResourceArns []string `json:"ResourceArns,omitempty"`
}

type DescribeTagsOutput struct {
	TagDescriptions []TagDescription `json:"TagDescriptions,omitempty"`
}

type DescribeTargetGroupAttributesInput struct {
	TargetGroupArn *string `json:"TargetGroupArn,omitempty"`
}

type DescribeTargetGroupAttributesOutput struct {
	Attributes []TargetGroupAttribute `json:"Attributes,omitempty"`
}

type DescribeTargetGroupsInput struct {
	LoadBalancerArn *string  `json:"LoadBalancerArn,omitempty"`
	TargetGroupArns []string `json:"TargetGroupArns,omitempty"`
	Names           []string `json:"Names,omitempty"`
	Marker          *string  `json:"Marker,omitempty"`
	PageSize        *int     `json:"PageSize,omitempty"`
}

type DescribeTargetGroupsOutput struct {
	TargetGroups []TargetGroup `json:"TargetGroups,omitempty"`
	NextMarker   *string       `json:"NextMarker,omitempty"`
}

type DescribeTargetHealthInput struct {
	TargetGroupArn *string             `json:"TargetGroupArn,omitempty"`
	Targets        []TargetDescription `json:"Targets,omitempty"`
	Include        []string            `json:"Include,omitempty"`
}

type DescribeTargetHealthOutput struct {
	TargetHealthDescriptions []TargetHealthDescription `json:"TargetHealthDescriptions,omitempty"`
}

type DescribeTrustStoresInput struct {
	TrustStoreArns []string `json:"TrustStoreArns,omitempty"`
	Names          []string `json:"Names,omitempty"`
	Marker         *string  `json:"Marker,omitempty"`
	PageSize       *int     `json:"PageSize,omitempty"`
}

type DescribeTrustStoresOutput struct {
	TrustStores []TrustStore `json:"TrustStores,omitempty"`
	NextMarker  *string      `json:"NextMarker,omitempty"`
}

type FixedResponseActionConfig struct {
	MessageBody *string `json:"MessageBody,omitempty"`
	StatusCode  *string `json:"StatusCode,omitempty"`
	ContentType *string `json:"ContentType,omitempty"`
}

type ForwardActionConfig struct {
	TargetGroups                []TargetGroupTuple           `json:"TargetGroups,omitempty"`
	TargetGroupStickinessConfig *TargetGroupStickinessConfig `json:"TargetGroupStickinessConfig,omitempty"`
}

type HostHeaderConditionConfig struct {
	Values      []string `json:"Values,omitempty"`
	RegexValues []string `json:"RegexValues,omitempty"`
}

type HostHeaderRewriteConfig struct {
	Rewrites []RewriteConfig `json:"Rewrites,omitempty"`
}

type HttpHeaderConditionConfig struct {
	HttpHeaderName *string  `json:"HttpHeaderName,omitempty"`
	Values         []string `json:"Values,omitempty"`
	RegexValues    []string `json:"RegexValues,omitempty"`
}

type HttpRequestMethodConditionConfig struct {
	Values []string `json:"Values,omitempty"`
}

type IpamPools struct {
	Ipv4IpamPoolId *string `json:"Ipv4IpamPoolId,omitempty"`
}

type JwtValidationActionAdditionalClaim struct {
	Format *string  `json:"Format,omitempty"`
	Name   *string  `json:"Name,omitempty"`
	Values []string `json:"Values,omitempty"`
}

type JwtValidationActionConfig struct {
	JwksEndpoint     *string                              `json:"JwksEndpoint,omitempty"`
	Issuer           *string                              `json:"Issuer,omitempty"`
	AdditionalClaims []JwtValidationActionAdditionalClaim `json:"AdditionalClaims,omitempty"`
}

type Listener struct {
	ListenerArn          *string                         `json:"ListenerArn,omitempty"`
	LoadBalancerArn      *string                         `json:"LoadBalancerArn,omitempty"`
	Port                 *int                            `json:"Port,omitempty"`
	Protocol             *string                         `json:"Protocol,omitempty"`
	Certificates         []Certificate                   `json:"Certificates,omitempty"`
	SslPolicy            *string                         `json:"SslPolicy,omitempty"`
	DefaultActions       []Action                        `json:"DefaultActions,omitempty"`
	AlpnPolicy           []string                        `json:"AlpnPolicy,omitempty"`
	MutualAuthentication *MutualAuthenticationAttributes `json:"MutualAuthentication,omitempty"`
}

type ListenerAttribute struct {
	Key   *string `json:"Key,omitempty"`
	Value *string `json:"Value,omitempty"`
}

type LoadBalancer struct {
	LoadBalancerArn                                      *string            `json:"LoadBalancerArn,omitempty"`
	DNSName                                              *string            `json:"DNSName,omitempty"`
	CanonicalHostedZoneId                                *string            `json:"CanonicalHostedZoneId,omitempty"`
	CreatedTime                                          protocol.Time      `json:"CreatedTime,omitempty"`
	LoadBalancerName                                     *string            `json:"LoadBalancerName,omitempty"`
	Scheme                                               *string            `json:"Scheme,omitempty"`
	VpcId                                                *string            `json:"VpcId,omitempty"`
	State                                                *LoadBalancerState `json:"State,omitempty"`
	Type                                                 *string            `json:"Type,omitempty"`
	AvailabilityZones                                    []AvailabilityZone `json:"AvailabilityZones,omitempty"`
	SecurityGroups                                       []string           `json:"SecurityGroups,omitempty"`
	IpAddressType                                        *string            `json:"IpAddressType,omitempty"`
	CustomerOwnedIpv4Pool                                *string            `json:"CustomerOwnedIpv4Pool,omitempty"`
	EnforceSecurityGroupInboundRulesOnPrivateLinkTraffic *string            `json:"EnforceSecurityGroupInboundRulesOnPrivateLinkTraffic,omitempty"`
	EnablePrefixForIpv6SourceNat                         *string            `json:"EnablePrefixForIpv6SourceNat,omitempty"`
	IpamPools                                            *IpamPools         `json:"IpamPools,omitempty"`
}

type LoadBalancerAddress struct {
	IpAddress          *string `json:"IpAddress,omitempty"`
	AllocationId       *string `json:"AllocationId,omitempty"`
	PrivateIPv4Address *string `json:"PrivateIPv4Address,omitempty"`
	IPv6Address        *string `json:"IPv6Address,omitempty"`
}

type LoadBalancerAttribute struct {
	Key   *string `json:"Key,omitempty"`
	Value *string `json:"Value,omitempty"`
}

type LoadBalancerState struct {
	Code   *string `json:"Code,omitempty"`
	Reason *string `json:"Reason,omitempty"`
}

type Matcher struct {
	HttpCode *string `json:"HttpCode,omitempty"`
	GrpcCode *string `json:"GrpcCode,omitempty"`
}

type ModifyListenerAttributesInput struct {
	ListenerArn *string             `json:"ListenerArn,omitempty"`
	Attributes  []ListenerAttribute `json:"Attributes,omitempty"`
}

type ModifyListenerAttributesOutput struct {
	Attributes []ListenerAttribute `json:"Attributes,omitempty"`
}

type ModifyListenerInput struct {
	ListenerArn          *string                         `json:"ListenerArn,omitempty"`
	Port                 *int                            `json:"Port,omitempty"`
	Protocol             *string                         `json:"Protocol,omitempty"`
	SslPolicy            *string                         `json:"SslPolicy,omitempty"`
	Certificates         []Certificate                   `json:"Certificates,omitempty"`
	DefaultActions       []Action                        `json:"DefaultActions,omitempty"`
	AlpnPolicy           []string                        `json:"AlpnPolicy,omitempty"`
	MutualAuthentication *MutualAuthenticationAttributes `json:"MutualAuthentication,omitempty"`
}

type ModifyListenerOutput struct {
	Listeners []Listener `json:"Listeners,omitempty"`
}

type ModifyLoadBalancerAttributesInput struct {
	LoadBalancerArn *string                 `json:"LoadBalancerArn,omitempty"`
	Attributes      []LoadBalancerAttribute `json:"Attributes,omitempty"`
}

type ModifyLoadBalancerAttributesOutput struct {
	Attributes []LoadBalancerAttribute `json:"Attributes,omitempty"`
}

type ModifyRuleInput struct {
	RuleArn         *string         `json:"RuleArn,omitempty"`
	Conditions      []RuleCondition `json:"Conditions,omitempty"`
	Actions         []Action        `json:"Actions,omitempty"`
	Transforms      []RuleTransform `json:"Transforms,omitempty"`
	ResetTransforms *bool           `json:"ResetTransforms,omitempty"`
}

type ModifyRuleOutput struct {
	Rules []Rule `json:"Rules,omitempty"`
}

type ModifyTargetGroupAttributesInput struct {
	TargetGroupArn *string                `json:"TargetGroupArn,omitempty"`
	Attributes     []TargetGroupAttribute `json:"Attributes,omitempty"`
}

type ModifyTargetGroupAttributesOutput struct {
	Attributes []TargetGroupAttribute `json:"Attributes,omitempty"`
}

type ModifyTargetGroupInput struct {
	TargetGroupArn             *string  `json:"TargetGroupArn,omitempty"`
	HealthCheckProtocol        *string  `json:"HealthCheckProtocol,omitempty"`
	HealthCheckPort            *string  `json:"HealthCheckPort,omitempty"`
	HealthCheckPath            *string  `json:"HealthCheckPath,omitempty"`
	HealthCheckEnabled         *bool    `json:"HealthCheckEnabled,omitempty"`
	HealthCheckIntervalSeconds *int     `json:"HealthCheckIntervalSeconds,omitempty"`
	HealthCheckTimeoutSeconds  *int     `json:"HealthCheckTimeoutSeconds,omitempty"`
	HealthyThresholdCount      *int     `json:"HealthyThresholdCount,omitempty"`
	UnhealthyThresholdCount    *int     `json:"UnhealthyThresholdCount,omitempty"`
	Matcher                    *Matcher `json:"Matcher,omitempty"`
}

type ModifyTargetGroupOutput struct {
	TargetGroups []TargetGroup `json:"TargetGroups,omitempty"`
}

type ModifyTrustStoreInput struct {
	TrustStoreArn                       *string `json:"TrustStoreArn,omitempty"`
	CaCertificatesBundleS3Bucket        *string `json:"CaCertificatesBundleS3Bucket,omitempty"`
	CaCertificatesBundleS3Key           *string `json:"CaCertificatesBundleS3Key,omitempty"`
	CaCertificatesBundleS3ObjectVersion *string `json:"CaCertificatesBundleS3ObjectVersion,omitempty"`
}

type ModifyTrustStoreOutput struct {
	TrustStores []TrustStore `json:"TrustStores,omitempty"`
}

type MutualAuthenticationAttributes struct {
	Mode                          *string `json:"Mode,omitempty"`
	TrustStoreArn                 *string `json:"TrustStoreArn,omitempty"`
	IgnoreClientCertificateExpiry *bool   `json:"IgnoreClientCertificateExpiry,omitempty"`
	TrustStoreAssociationStatus   *string `json:"TrustStoreAssociationStatus,omitempty"`
	AdvertiseTrustStoreCaNames    *string `json:"AdvertiseTrustStoreCaNames,omitempty"`
}

type PathPatternConditionConfig struct {
	Values      []string `json:"Values,omitempty"`
	RegexValues []string `json:"RegexValues,omitempty"`
}

type QueryStringConditionConfig struct {
	Values []QueryStringKeyValuePair `json:"Values,omitempty"`
}

type QueryStringKeyValuePair struct {
	Key   *string `json:"Key,omitempty"`
	Value *string `json:"Value,omitempty"`
}

type RedirectActionConfig struct {
	Protocol   *string `json:"Protocol,omitempty"`
	Port       *string `json:"Port,omitempty"`
	Host       *string `json:"Host,omitempty"`
	Path       *string `json:"Path,omitempty"`
	Query      *string `json:"Query,omitempty"`
	StatusCode *string `json:"StatusCode,omitempty"`
}

type RegisterTargetsInput struct {
	TargetGroupArn *string             `json:"TargetGroupArn,omitempty"`
	Targets        []TargetDescription `json:"Targets,omitempty"`
}

type RegisterTargetsOutput struct {
}

type RemoveListenerCertificatesInput struct {
	ListenerArn  *string       `json:"ListenerArn,omitempty"`
	Certificates []Certificate `json:"Certificates,omitempty"`
}

type RemoveListenerCertificatesOutput struct {
}

type RemoveTagsInput struct {
	ResourceArns []string `json:"ResourceArns,omitempty"`
	TagKeys      []string `json:"TagKeys,omitempty"`
}

type RemoveTagsOutput struct {
}

type RewriteConfig struct {
	Regex   *string `json:"Regex,omitempty"`
	Replace *string `json:"Replace,omitempty"`
}

type Rule struct {
	RuleArn    *string         `json:"RuleArn,omitempty"`
	Priority   *string         `json:"Priority,omitempty"`
	Conditions []RuleCondition `json:"Conditions,omitempty"`
	Actions    []Action        `json:"Actions,omitempty"`
	IsDefault  *bool           `json:"IsDefault,omitempty"`
	Transforms []RuleTransform `json:"Transforms,omitempty"`
}

type RuleCondition struct {
	Field                   *string                           `json:"Field,omitempty"`
	Values                  []string                          `json:"Values,omitempty"`
	HostHeaderConfig        *HostHeaderConditionConfig        `json:"HostHeaderConfig,omitempty"`
	PathPatternConfig       *PathPatternConditionConfig       `json:"PathPatternConfig,omitempty"`
	HttpHeaderConfig        *HttpHeaderConditionConfig        `json:"HttpHeaderConfig,omitempty"`
	QueryStringConfig       *QueryStringConditionConfig       `json:"QueryStringConfig,omitempty"`
	HttpRequestMethodConfig *HttpRequestMethodConditionConfig `json:"HttpRequestMethodConfig,omitempty"`
	SourceIpConfig          *SourceIpConditionConfig          `json:"SourceIpConfig,omitempty"`
	RegexValues             []string                          `json:"RegexValues,omitempty"`
}

type RulePriorityPair struct {
	RuleArn  *string `json:"RuleArn,omitempty"`
	Priority *int    `json:"Priority,omitempty"`
}

type RuleTransform struct {
	Type                    *string                  `json:"Type,omitempty"`
	HostHeaderRewriteConfig *HostHeaderRewriteConfig `json:"HostHeaderRewriteConfig,omitempty"`
	UrlRewriteConfig        *UrlRewriteConfig        `json:"UrlRewriteConfig,omitempty"`
}

type SetIpAddressTypeInput struct {
	LoadBalancerArn *string `json:"LoadBalancerArn,omitempty"`
	IpAddressType   *string `json:"IpAddressType,omitempty"`
}

type SetIpAddressTypeOutput struct {
	IpAddressType *string `json:"IpAddressType,omitempty"`
}

type SetRulePrioritiesInput struct {
	RulePriorities []RulePriorityPair `json:"RulePriorities,omitempty"`
}

type SetRulePrioritiesOutput struct {
	Rules []Rule `json:"Rules,omitempty"`
}

type SetSecurityGroupsInput struct {
	LoadBalancerArn                                      *string  `json:"LoadBalancerArn,omitempty"`
	SecurityGroups                                       []string `json:"SecurityGroups,omitempty"`
	EnforceSecurityGroupInboundRulesOnPrivateLinkTraffic *string  `json:"EnforceSecurityGroupInboundRulesOnPrivateLinkTraffic,omitempty"`
}

type SetSecurityGroupsOutput struct {
	SecurityGroupIds                                     []string `json:"SecurityGroupIds,omitempty"`
	EnforceSecurityGroupInboundRulesOnPrivateLinkTraffic *string  `json:"EnforceSecurityGroupInboundRulesOnPrivateLinkTraffic,omitempty"`
}

type SetSubnetsInput struct {
	LoadBalancerArn              *string         `json:"LoadBalancerArn,omitempty"`
	Subnets                      []string        `json:"Subnets,omitempty"`
	SubnetMappings               []SubnetMapping `json:"SubnetMappings,omitempty"`
	IpAddressType                *string         `json:"IpAddressType,omitempty"`
	EnablePrefixForIpv6SourceNat *string         `json:"EnablePrefixForIpv6SourceNat,omitempty"`
}

type SetSubnetsOutput struct {
	AvailabilityZones            []AvailabilityZone `json:"AvailabilityZones,omitempty"`
	IpAddressType                *string            `json:"IpAddressType,omitempty"`
	EnablePrefixForIpv6SourceNat *string            `json:"EnablePrefixForIpv6SourceNat,omitempty"`
}

type SourceIpConditionConfig struct {
	Values        []string `json:"Values,omitempty"`
	IpAddressType *string  `json:"IpAddressType,omitempty"`
}

type SubnetMapping struct {
	SubnetId            *string `json:"SubnetId,omitempty"`
	AllocationId        *string `json:"AllocationId,omitempty"`
	PrivateIPv4Address  *string `json:"PrivateIPv4Address,omitempty"`
	IPv6Address         *string `json:"IPv6Address,omitempty"`
	SourceNatIpv6Prefix *string `json:"SourceNatIpv6Prefix,omitempty"`
}

type Tag struct {
	Key   *string `json:"Key,omitempty"`
	Value *string `json:"Value,omitempty"`
}

type TagDescription struct {
	ResourceArn *string `json:"ResourceArn,omitempty"`
	Tags        []Tag   `json:"Tags,omitempty"`
}

type TargetDescription struct {
	Id               *string `json:"Id,omitempty"`
	Port             *int    `json:"Port,omitempty"`
	AvailabilityZone *string `json:"AvailabilityZone,omitempty"`
	QuicServerId     *string `json:"QuicServerId,omitempty"`
}

type TargetGroup struct {
	TargetGroupArn             *string  `json:"TargetGroupArn,omitempty"`
	TargetGroupName            *string  `json:"TargetGroupName,omitempty"`
	Protocol                   *string  `json:"Protocol,omitempty"`
	Port                       *int     `json:"Port,omitempty"`
	VpcId                      *string  `json:"VpcId,omitempty"`
	HealthCheckProtocol        *string  `json:"HealthCheckProtocol,omitempty"`
	HealthCheckPort            *string  `json:"HealthCheckPort,omitempty"`
	HealthCheckEnabled         *bool    `json:"HealthCheckEnabled,omitempty"`
	HealthCheckIntervalSeconds *int     `json:"HealthCheckIntervalSeconds,omitempty"`
	HealthCheckTimeoutSeconds  *int     `json:"HealthCheckTimeoutSeconds,omitempty"`
	HealthyThresholdCount      *int     `json:"HealthyThresholdCount,omitempty"`
	UnhealthyThresholdCount    *int     `json:"UnhealthyThresholdCount,omitempty"`
	HealthCheckPath            *string  `json:"HealthCheckPath,omitempty"`
	Matcher                    *Matcher `json:"Matcher,omitempty"`
	LoadBalancerArns           []string `json:"LoadBalancerArns,omitempty"`
	TargetType                 *string  `json:"TargetType,omitempty"`
	ProtocolVersion            *string  `json:"ProtocolVersion,omitempty"`
	IpAddressType              *string  `json:"IpAddressType,omitempty"`
	TargetControlPort          *int     `json:"TargetControlPort,omitempty"`
}

type TargetGroupAttribute struct {
	Key   *string `json:"Key,omitempty"`
	Value *string `json:"Value,omitempty"`
}

type TargetGroupStickinessConfig struct {
	Enabled         *bool `json:"Enabled,omitempty"`
	DurationSeconds *int  `json:"DurationSeconds,omitempty"`
}

type TargetGroupTuple struct {
	TargetGroupArn *string `json:"TargetGroupArn,omitempty"`
	Weight         *int    `json:"Weight,omitempty"`
}

type TargetHealth struct {
	State       *string `json:"State,omitempty"`
	Reason      *string `json:"Reason,omitempty"`
	Description *string `json:"Description,omitempty"`
}

type TargetHealthDescription struct {
	Target                 *TargetDescription      `json:"Target,omitempty"`
	HealthCheckPort        *string                 `json:"HealthCheckPort,omitempty"`
	TargetHealth           *TargetHealth           `json:"TargetHealth,omitempty"`
	AnomalyDetection       *AnomalyDetection       `json:"AnomalyDetection,omitempty"`
	AdministrativeOverride *AdministrativeOverride `json:"AdministrativeOverride,omitempty"`
}

type TrustStore struct {
	Name                   *string `json:"Name,omitempty"`
	TrustStoreArn          *string `json:"TrustStoreArn,omitempty"`
	Status                 *string `json:"Status,omitempty"`
	NumberOfCaCertificates *int    `json:"NumberOfCaCertificates,omitempty"`
	TotalRevokedEntries    *int64  `json:"TotalRevokedEntries,omitempty"`
}

type UrlRewriteConfig struct {
	Rewrites []RewriteConfig `json:"Rewrites,omitempty"`
}

func (s *Service) register() {
	register[AddListenerCertificatesInput, AddListenerCertificatesOutput](s, "AddListenerCertificates")
	register[AddTagsInput, AddTagsOutput](s, "AddTags")
	register[CreateListenerInput, CreateListenerOutput](s, "CreateListener")
	register[CreateLoadBalancerInput, CreateLoadBalancerOutput](s, "CreateLoadBalancer")
	register[CreateRuleInput, CreateRuleOutput](s, "CreateRule")
	register[CreateTargetGroupInput, CreateTargetGroupOutput](s, "CreateTargetGroup")
	register[CreateTrustStoreInput, CreateTrustStoreOutput](s, "CreateTrustStore")
	register[DeleteListenerInput, DeleteListenerOutput](s, "DeleteListener")
	register[DeleteLoadBalancerInput, DeleteLoadBalancerOutput](s, "DeleteLoadBalancer")
	register[DeleteRuleInput, DeleteRuleOutput](s, "DeleteRule")
	register[DeleteTargetGroupInput, DeleteTargetGroupOutput](s, "DeleteTargetGroup")
	register[DeleteTrustStoreInput, DeleteTrustStoreOutput](s, "DeleteTrustStore")
	register[DeregisterTargetsInput, DeregisterTargetsOutput](s, "DeregisterTargets")
	register[DescribeListenerAttributesInput, DescribeListenerAttributesOutput](s, "DescribeListenerAttributes")
	register[DescribeListenerCertificatesInput, DescribeListenerCertificatesOutput](s, "DescribeListenerCertificates")
	register[DescribeListenersInput, DescribeListenersOutput](s, "DescribeListeners")
	register[DescribeLoadBalancerAttributesInput, DescribeLoadBalancerAttributesOutput](s, "DescribeLoadBalancerAttributes")
	register[DescribeLoadBalancersInput, DescribeLoadBalancersOutput](s, "DescribeLoadBalancers")
	register[DescribeRulesInput, DescribeRulesOutput](s, "DescribeRules")
	register[DescribeTagsInput, DescribeTagsOutput](s, "DescribeTags")
	register[DescribeTargetGroupAttributesInput, DescribeTargetGroupAttributesOutput](s, "DescribeTargetGroupAttributes")
	register[DescribeTargetGroupsInput, DescribeTargetGroupsOutput](s, "DescribeTargetGroups")
	register[DescribeTargetHealthInput, DescribeTargetHealthOutput](s, "DescribeTargetHealth")
	register[DescribeTrustStoresInput, DescribeTrustStoresOutput](s, "DescribeTrustStores")
	register[ModifyListenerInput, ModifyListenerOutput](s, "ModifyListener")
	register[ModifyListenerAttributesInput, ModifyListenerAttributesOutput](s, "ModifyListenerAttributes")
	register[ModifyLoadBalancerAttributesInput, ModifyLoadBalancerAttributesOutput](s, "ModifyLoadBalancerAttributes")
	register[ModifyRuleInput, ModifyRuleOutput](s, "ModifyRule")
	register[ModifyTargetGroupInput, ModifyTargetGroupOutput](s, "ModifyTargetGroup")
	register[ModifyTargetGroupAttributesInput, ModifyTargetGroupAttributesOutput](s, "ModifyTargetGroupAttributes")
	register[ModifyTrustStoreInput, ModifyTrustStoreOutput](s, "ModifyTrustStore")
	register[RegisterTargetsInput, RegisterTargetsOutput](s, "RegisterTargets")
	register[RemoveListenerCertificatesInput, RemoveListenerCertificatesOutput](s, "RemoveListenerCertificates")
	register[RemoveTagsInput, RemoveTagsOutput](s, "RemoveTags")
	register[SetIpAddressTypeInput, SetIpAddressTypeOutput](s, "SetIpAddressType")
	register[SetRulePrioritiesInput, SetRulePrioritiesOutput](s, "SetRulePriorities")
	register[SetSecurityGroupsInput, SetSecurityGroupsOutput](s, "SetSecurityGroups")
	register[SetSubnetsInput, SetSubnetsOutput](s, "SetSubnets")
}
