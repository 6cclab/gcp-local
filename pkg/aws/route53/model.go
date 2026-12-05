// XML shapes from the Route 53 2013-04-01 Smithy model.
package route53

import "time"

type ActivateKeySigningKeyRequest struct {
	HostedZoneId string `xml:"-" httpLabel:"HostedZoneId"`
	Name         string `xml:"-" httpLabel:"Name"`
}

type ActivateKeySigningKeyResponse struct {
	ChangeInfo ChangeInfo `xml:"ChangeInfo"`
}

type AlarmIdentifier struct {
	Region string `xml:"Region"`
	Name   string `xml:"Name"`
}

type AliasTarget struct {
	HostedZoneId         string `xml:"HostedZoneId"`
	DNSName              string `xml:"DNSName"`
	EvaluateTargetHealth bool   `xml:"EvaluateTargetHealth"`
}

type AssociateVPCWithHostedZoneRequest struct {
	HostedZoneId string `xml:"-" httpLabel:"HostedZoneId"`
	VPC          VPC    `xml:"VPC"`
	Comment      string `xml:"Comment,omitempty"`
}

type AssociateVPCWithHostedZoneResponse struct {
	ChangeInfo ChangeInfo `xml:"ChangeInfo"`
}

type Change struct {
	Action            string            `xml:"Action"`
	ResourceRecordSet ResourceRecordSet `xml:"ResourceRecordSet"`
}

type ChangeBatch struct {
	Comment string   `xml:"Comment,omitempty"`
	Changes []Change `xml:"Changes>Change"`
}

type ChangeInfo struct {
	Id          string    `xml:"Id"`
	Status      string    `xml:"Status"`
	SubmittedAt time.Time `xml:"SubmittedAt"`
	Comment     string    `xml:"Comment,omitempty"`
}

type ChangeResourceRecordSetsRequest struct {
	HostedZoneId string      `xml:"-" httpLabel:"HostedZoneId"`
	ChangeBatch  ChangeBatch `xml:"ChangeBatch"`
}

type ChangeResourceRecordSetsResponse struct {
	ChangeInfo ChangeInfo `xml:"ChangeInfo"`
}

type ChangeTagsForResourceRequest struct {
	ResourceType  string   `xml:"-" httpLabel:"ResourceType"`
	ResourceId    string   `xml:"-" httpLabel:"ResourceId"`
	AddTags       []Tag    `xml:"AddTags>Tag"`
	RemoveTagKeys []string `xml:"RemoveTagKeys>Key"`
}

type ChangeTagsForResourceResponse struct {
}

type CidrRoutingConfig struct {
	CollectionId string `xml:"CollectionId"`
	LocationName string `xml:"LocationName"`
}

type CloudWatchAlarmConfiguration struct {
	EvaluationPeriods  int         `xml:"EvaluationPeriods"`
	Threshold          float64     `xml:"Threshold"`
	ComparisonOperator string      `xml:"ComparisonOperator"`
	Period             int         `xml:"Period"`
	MetricName         string      `xml:"MetricName"`
	Namespace          string      `xml:"Namespace"`
	Statistic          string      `xml:"Statistic"`
	Dimensions         []Dimension `xml:"Dimensions>Dimension"`
}

type Coordinates struct {
	Latitude  string `xml:"Latitude"`
	Longitude string `xml:"Longitude"`
}

type CreateHealthCheckRequest struct {
	CallerReference   string            `xml:"CallerReference"`
	HealthCheckConfig HealthCheckConfig `xml:"HealthCheckConfig"`
}

type CreateHealthCheckResponse struct {
	HealthCheck HealthCheck `xml:"HealthCheck"`
	Location    string      `xml:"-" httpHeader:"Location"`
}

type CreateHostedZoneRequest struct {
	Name             string            `xml:"Name"`
	VPC              *VPC              `xml:"VPC,omitempty"`
	CallerReference  string            `xml:"CallerReference"`
	HostedZoneConfig *HostedZoneConfig `xml:"HostedZoneConfig,omitempty"`
	DelegationSetId  string            `xml:"DelegationSetId,omitempty"`
}

type CreateHostedZoneResponse struct {
	HostedZone    HostedZone    `xml:"HostedZone"`
	ChangeInfo    ChangeInfo    `xml:"ChangeInfo"`
	DelegationSet DelegationSet `xml:"DelegationSet"`
	VPC           *VPC          `xml:"VPC,omitempty"`
	Location      string        `xml:"-" httpHeader:"Location"`
}

type CreateKeySigningKeyRequest struct {
	CallerReference         string `xml:"CallerReference"`
	HostedZoneId            string `xml:"HostedZoneId"`
	KeyManagementServiceArn string `xml:"KeyManagementServiceArn"`
	Name                    string `xml:"Name"`
	Status                  string `xml:"Status"`
}

type CreateKeySigningKeyResponse struct {
	ChangeInfo    ChangeInfo    `xml:"ChangeInfo"`
	KeySigningKey KeySigningKey `xml:"KeySigningKey"`
	Location      string        `xml:"-" httpHeader:"Location"`
}

type CreateQueryLoggingConfigRequest struct {
	HostedZoneId              string `xml:"HostedZoneId"`
	CloudWatchLogsLogGroupArn string `xml:"CloudWatchLogsLogGroupArn"`
}

type CreateQueryLoggingConfigResponse struct {
	QueryLoggingConfig QueryLoggingConfig `xml:"QueryLoggingConfig"`
	Location           string             `xml:"-" httpHeader:"Location"`
}

type CreateReusableDelegationSetRequest struct {
	CallerReference string `xml:"CallerReference"`
	HostedZoneId    string `xml:"HostedZoneId,omitempty"`
}

type CreateReusableDelegationSetResponse struct {
	DelegationSet DelegationSet `xml:"DelegationSet"`
	Location      string        `xml:"-" httpHeader:"Location"`
}

type CreateTrafficPolicyInstanceRequest struct {
	HostedZoneId         string `xml:"HostedZoneId"`
	Name                 string `xml:"Name"`
	TTL                  int64  `xml:"TTL"`
	TrafficPolicyId      string `xml:"TrafficPolicyId"`
	TrafficPolicyVersion int    `xml:"TrafficPolicyVersion"`
}

type CreateTrafficPolicyInstanceResponse struct {
	TrafficPolicyInstance TrafficPolicyInstance `xml:"TrafficPolicyInstance"`
	Location              string                `xml:"-" httpHeader:"Location"`
}

type CreateTrafficPolicyRequest struct {
	Name     string `xml:"Name"`
	Document string `xml:"Document"`
	Comment  string `xml:"Comment,omitempty"`
}

type CreateTrafficPolicyResponse struct {
	TrafficPolicy TrafficPolicy `xml:"TrafficPolicy"`
	Location      string        `xml:"-" httpHeader:"Location"`
}

type CreateTrafficPolicyVersionRequest struct {
	Id       string `xml:"-" httpLabel:"Id"`
	Document string `xml:"Document"`
	Comment  string `xml:"Comment,omitempty"`
}

type CreateTrafficPolicyVersionResponse struct {
	TrafficPolicy TrafficPolicy `xml:"TrafficPolicy"`
	Location      string        `xml:"-" httpHeader:"Location"`
}

type DNSSECStatus struct {
	ServeSignature string `xml:"ServeSignature,omitempty"`
	StatusMessage  string `xml:"StatusMessage,omitempty"`
}

type DeactivateKeySigningKeyRequest struct {
	HostedZoneId string `xml:"-" httpLabel:"HostedZoneId"`
	Name         string `xml:"-" httpLabel:"Name"`
}

type DeactivateKeySigningKeyResponse struct {
	ChangeInfo ChangeInfo `xml:"ChangeInfo"`
}

type DelegationSet struct {
	Id              string   `xml:"Id,omitempty"`
	CallerReference string   `xml:"CallerReference,omitempty"`
	NameServers     []string `xml:"NameServers>NameServer"`
}

type DeleteHealthCheckRequest struct {
	HealthCheckId string `xml:"-" httpLabel:"HealthCheckId"`
}

type DeleteHealthCheckResponse struct {
}

type DeleteHostedZoneRequest struct {
	Id string `xml:"-" httpLabel:"Id"`
}

type DeleteHostedZoneResponse struct {
	ChangeInfo ChangeInfo `xml:"ChangeInfo"`
}

type DeleteKeySigningKeyRequest struct {
	HostedZoneId string `xml:"-" httpLabel:"HostedZoneId"`
	Name         string `xml:"-" httpLabel:"Name"`
}

type DeleteKeySigningKeyResponse struct {
	ChangeInfo ChangeInfo `xml:"ChangeInfo"`
}

type DeleteQueryLoggingConfigRequest struct {
	Id string `xml:"-" httpLabel:"Id"`
}

type DeleteQueryLoggingConfigResponse struct {
}

type DeleteReusableDelegationSetRequest struct {
	Id string `xml:"-" httpLabel:"Id"`
}

type DeleteReusableDelegationSetResponse struct {
}

type DeleteTrafficPolicyInstanceRequest struct {
	Id string `xml:"-" httpLabel:"Id"`
}

type DeleteTrafficPolicyInstanceResponse struct {
}

type DeleteTrafficPolicyRequest struct {
	Id      string `xml:"-" httpLabel:"Id"`
	Version int    `xml:"-" httpLabel:"Version"`
}

type DeleteTrafficPolicyResponse struct {
}

type Dimension struct {
	Name  string `xml:"Name"`
	Value string `xml:"Value"`
}

type DisableHostedZoneDNSSECRequest struct {
	HostedZoneId string `xml:"-" httpLabel:"HostedZoneId"`
}

type DisableHostedZoneDNSSECResponse struct {
	ChangeInfo ChangeInfo `xml:"ChangeInfo"`
}

type DisassociateVPCFromHostedZoneRequest struct {
	HostedZoneId string `xml:"-" httpLabel:"HostedZoneId"`
	VPC          VPC    `xml:"VPC"`
	Comment      string `xml:"Comment,omitempty"`
}

type DisassociateVPCFromHostedZoneResponse struct {
	ChangeInfo ChangeInfo `xml:"ChangeInfo"`
}

type EnableHostedZoneDNSSECRequest struct {
	HostedZoneId string `xml:"-" httpLabel:"HostedZoneId"`
}

type EnableHostedZoneDNSSECResponse struct {
	ChangeInfo ChangeInfo `xml:"ChangeInfo"`
}

type GeoLocation struct {
	ContinentCode   string `xml:"ContinentCode,omitempty"`
	CountryCode     string `xml:"CountryCode,omitempty"`
	SubdivisionCode string `xml:"SubdivisionCode,omitempty"`
}

type GeoProximityLocation struct {
	AWSRegion      string       `xml:"AWSRegion,omitempty"`
	LocalZoneGroup string       `xml:"LocalZoneGroup,omitempty"`
	Coordinates    *Coordinates `xml:"Coordinates,omitempty"`
	Bias           int          `xml:"Bias,omitempty"`
}

type GetChangeRequest struct {
	Id string `xml:"-" httpLabel:"Id"`
}

type GetChangeResponse struct {
	ChangeInfo ChangeInfo `xml:"ChangeInfo"`
}

type GetDNSSECRequest struct {
	HostedZoneId string `xml:"-" httpLabel:"HostedZoneId"`
}

type GetDNSSECResponse struct {
	Status         DNSSECStatus    `xml:"Status"`
	KeySigningKeys []KeySigningKey `xml:"KeySigningKeys>member"`
}

type GetHealthCheckCountRequest struct {
}

type GetHealthCheckCountResponse struct {
	HealthCheckCount int64 `xml:"HealthCheckCount"`
}

type GetHealthCheckLastFailureReasonRequest struct {
	HealthCheckId string `xml:"-" httpLabel:"HealthCheckId"`
}

type GetHealthCheckLastFailureReasonResponse struct {
	HealthCheckObservations []HealthCheckObservation `xml:"HealthCheckObservations>HealthCheckObservation"`
}

type GetHealthCheckRequest struct {
	HealthCheckId string `xml:"-" httpLabel:"HealthCheckId"`
}

type GetHealthCheckResponse struct {
	HealthCheck HealthCheck `xml:"HealthCheck"`
}

type GetHealthCheckStatusRequest struct {
	HealthCheckId string `xml:"-" httpLabel:"HealthCheckId"`
}

type GetHealthCheckStatusResponse struct {
	HealthCheckObservations []HealthCheckObservation `xml:"HealthCheckObservations>HealthCheckObservation"`
}

type GetHostedZoneCountRequest struct {
}

type GetHostedZoneCountResponse struct {
	HostedZoneCount int64 `xml:"HostedZoneCount"`
}

type GetHostedZoneRequest struct {
	Id string `xml:"-" httpLabel:"Id"`
}

type GetHostedZoneResponse struct {
	HostedZone    HostedZone     `xml:"HostedZone"`
	DelegationSet *DelegationSet `xml:"DelegationSet,omitempty"`
	VPCs          []VPC          `xml:"VPCs>VPC"`
}

type GetQueryLoggingConfigRequest struct {
	Id string `xml:"-" httpLabel:"Id"`
}

type GetQueryLoggingConfigResponse struct {
	QueryLoggingConfig QueryLoggingConfig `xml:"QueryLoggingConfig"`
}

type GetReusableDelegationSetRequest struct {
	Id string `xml:"-" httpLabel:"Id"`
}

type GetReusableDelegationSetResponse struct {
	DelegationSet DelegationSet `xml:"DelegationSet"`
}

type GetTrafficPolicyInstanceCountRequest struct {
}

type GetTrafficPolicyInstanceCountResponse struct {
	TrafficPolicyInstanceCount int `xml:"TrafficPolicyInstanceCount"`
}

type GetTrafficPolicyInstanceRequest struct {
	Id string `xml:"-" httpLabel:"Id"`
}

type GetTrafficPolicyInstanceResponse struct {
	TrafficPolicyInstance TrafficPolicyInstance `xml:"TrafficPolicyInstance"`
}

type GetTrafficPolicyRequest struct {
	Id      string `xml:"-" httpLabel:"Id"`
	Version int    `xml:"-" httpLabel:"Version"`
}

type GetTrafficPolicyResponse struct {
	TrafficPolicy TrafficPolicy `xml:"TrafficPolicy"`
}

type HealthCheck struct {
	Id                           string                        `xml:"Id"`
	CallerReference              string                        `xml:"CallerReference"`
	LinkedService                *LinkedService                `xml:"LinkedService,omitempty"`
	HealthCheckConfig            HealthCheckConfig             `xml:"HealthCheckConfig"`
	HealthCheckVersion           int64                         `xml:"HealthCheckVersion"`
	CloudWatchAlarmConfiguration *CloudWatchAlarmConfiguration `xml:"CloudWatchAlarmConfiguration,omitempty"`
}

type HealthCheckConfig struct {
	IPAddress                    string           `xml:"IPAddress,omitempty"`
	Port                         int              `xml:"Port,omitempty"`
	Type                         string           `xml:"Type"`
	ResourcePath                 string           `xml:"ResourcePath,omitempty"`
	FullyQualifiedDomainName     string           `xml:"FullyQualifiedDomainName,omitempty"`
	SearchString                 string           `xml:"SearchString,omitempty"`
	RequestInterval              int              `xml:"RequestInterval,omitempty"`
	FailureThreshold             int              `xml:"FailureThreshold,omitempty"`
	MeasureLatency               bool             `xml:"MeasureLatency,omitempty"`
	Inverted                     bool             `xml:"Inverted,omitempty"`
	Disabled                     bool             `xml:"Disabled,omitempty"`
	HealthThreshold              *int             `xml:"HealthThreshold,omitempty"`
	ChildHealthChecks            []string         `xml:"ChildHealthChecks>ChildHealthCheck"`
	EnableSNI                    bool             `xml:"EnableSNI,omitempty"`
	Regions                      []string         `xml:"Regions>Region"`
	AlarmIdentifier              *AlarmIdentifier `xml:"AlarmIdentifier,omitempty"`
	InsufficientDataHealthStatus string           `xml:"InsufficientDataHealthStatus,omitempty"`
	RoutingControlArn            string           `xml:"RoutingControlArn,omitempty"`
}

type HealthCheckObservation struct {
	Region       string        `xml:"Region,omitempty"`
	IPAddress    string        `xml:"IPAddress,omitempty"`
	StatusReport *StatusReport `xml:"StatusReport,omitempty"`
}

type HostedZone struct {
	Id                     string              `xml:"Id"`
	Name                   string              `xml:"Name"`
	CallerReference        string              `xml:"CallerReference"`
	Config                 *HostedZoneConfig   `xml:"Config,omitempty"`
	ResourceRecordSetCount int64               `xml:"ResourceRecordSetCount,omitempty"`
	LinkedService          *LinkedService      `xml:"LinkedService,omitempty"`
	Features               *HostedZoneFeatures `xml:"Features,omitempty"`
}

type HostedZoneConfig struct {
	Comment     string `xml:"Comment,omitempty"`
	PrivateZone bool   `xml:"PrivateZone,omitempty"`
}

type HostedZoneFailureReasons struct {
	AcceleratedRecovery string `xml:"AcceleratedRecovery,omitempty"`
}

type HostedZoneFeatures struct {
	AcceleratedRecoveryStatus string                    `xml:"AcceleratedRecoveryStatus,omitempty"`
	FailureReasons            *HostedZoneFailureReasons `xml:"FailureReasons,omitempty"`
}

type KeySigningKey struct {
	Name                     string    `xml:"Name,omitempty"`
	KmsArn                   string    `xml:"KmsArn,omitempty"`
	Flag                     int       `xml:"Flag,omitempty"`
	SigningAlgorithmMnemonic string    `xml:"SigningAlgorithmMnemonic,omitempty"`
	SigningAlgorithmType     int       `xml:"SigningAlgorithmType,omitempty"`
	DigestAlgorithmMnemonic  string    `xml:"DigestAlgorithmMnemonic,omitempty"`
	DigestAlgorithmType      int       `xml:"DigestAlgorithmType,omitempty"`
	KeyTag                   int       `xml:"KeyTag,omitempty"`
	DigestValue              string    `xml:"DigestValue,omitempty"`
	PublicKey                string    `xml:"PublicKey,omitempty"`
	DSRecord                 string    `xml:"DSRecord,omitempty"`
	DNSKEYRecord             string    `xml:"DNSKEYRecord,omitempty"`
	Status                   string    `xml:"Status,omitempty"`
	StatusMessage            string    `xml:"StatusMessage,omitempty"`
	CreatedDate              time.Time `xml:"CreatedDate,omitempty"`
	LastModifiedDate         time.Time `xml:"LastModifiedDate,omitempty"`
}

type LinkedService struct {
	ServicePrincipal string `xml:"ServicePrincipal,omitempty"`
	Description      string `xml:"Description,omitempty"`
}

type ListHealthChecksRequest struct {
	Marker   string `xml:"-" httpQuery:"marker"`
	MaxItems int    `xml:"-" httpQuery:"maxitems"`
}

type ListHealthChecksResponse struct {
	HealthChecks []HealthCheck `xml:"HealthChecks>HealthCheck"`
	Marker       string        `xml:"Marker"`
	IsTruncated  bool          `xml:"IsTruncated"`
	NextMarker   string        `xml:"NextMarker,omitempty"`
	MaxItems     int           `xml:"MaxItems"`
}

type ListHostedZonesByNameRequest struct {
	DNSName      string `xml:"-" httpQuery:"dnsname"`
	HostedZoneId string `xml:"-" httpQuery:"hostedzoneid"`
	MaxItems     int    `xml:"-" httpQuery:"maxitems"`
}

type ListHostedZonesByNameResponse struct {
	HostedZones      []HostedZone `xml:"HostedZones>HostedZone"`
	DNSName          string       `xml:"DNSName,omitempty"`
	HostedZoneId     string       `xml:"HostedZoneId,omitempty"`
	IsTruncated      bool         `xml:"IsTruncated"`
	NextDNSName      string       `xml:"NextDNSName,omitempty"`
	NextHostedZoneId string       `xml:"NextHostedZoneId,omitempty"`
	MaxItems         int          `xml:"MaxItems"`
}

type ListHostedZonesRequest struct {
	Marker          string `xml:"-" httpQuery:"marker"`
	MaxItems        int    `xml:"-" httpQuery:"maxitems"`
	DelegationSetId string `xml:"-" httpQuery:"delegationsetid"`
	HostedZoneType  string `xml:"-" httpQuery:"hostedzonetype"`
}

type ListHostedZonesResponse struct {
	HostedZones []HostedZone `xml:"HostedZones>HostedZone"`
	Marker      string       `xml:"Marker"`
	IsTruncated bool         `xml:"IsTruncated"`
	NextMarker  string       `xml:"NextMarker,omitempty"`
	MaxItems    int          `xml:"MaxItems"`
}

type ListQueryLoggingConfigsRequest struct {
	HostedZoneId string `xml:"-" httpQuery:"hostedzoneid"`
	NextToken    string `xml:"-" httpQuery:"nexttoken"`
	MaxResults   int    `xml:"-" httpQuery:"maxresults"`
}

type ListQueryLoggingConfigsResponse struct {
	QueryLoggingConfigs []QueryLoggingConfig `xml:"QueryLoggingConfigs>QueryLoggingConfig"`
	NextToken           string               `xml:"NextToken,omitempty"`
}

type ListResourceRecordSetsRequest struct {
	NextToken string `xml:"-" json:",omitempty"`
	// Id is the parent zone identifier carried by the console resource catalog.
	Id                    string `xml:"-" json:",omitempty"`
	HostedZoneId          string `xml:"-" httpLabel:"HostedZoneId"`
	StartRecordName       string `xml:"-" httpQuery:"name"`
	StartRecordType       string `xml:"-" httpQuery:"type"`
	StartRecordIdentifier string `xml:"-" httpQuery:"identifier"`
	MaxItems              int    `xml:"-" httpQuery:"maxitems"`
}

type ListResourceRecordSetsResponse struct {
	NextToken            string              `xml:"-" json:",omitempty"`
	ResourceRecordSets   []ResourceRecordSet `xml:"ResourceRecordSets>ResourceRecordSet"`
	IsTruncated          bool                `xml:"IsTruncated"`
	NextRecordName       string              `xml:"NextRecordName,omitempty"`
	NextRecordType       string              `xml:"NextRecordType,omitempty"`
	NextRecordIdentifier string              `xml:"NextRecordIdentifier,omitempty"`
	MaxItems             int                 `xml:"MaxItems"`
}

type ListReusableDelegationSetsRequest struct {
	Marker   string `xml:"-" httpQuery:"marker"`
	MaxItems int    `xml:"-" httpQuery:"maxitems"`
}

type ListReusableDelegationSetsResponse struct {
	DelegationSets []DelegationSet `xml:"DelegationSets>DelegationSet"`
	Marker         string          `xml:"Marker"`
	IsTruncated    bool            `xml:"IsTruncated"`
	NextMarker     string          `xml:"NextMarker,omitempty"`
	MaxItems       int             `xml:"MaxItems"`
}

type ListTagsForResourceRequest struct {
	ResourceType string `xml:"-" httpLabel:"ResourceType"`
	ResourceId   string `xml:"-" httpLabel:"ResourceId"`
}

type ListTagsForResourceResponse struct {
	ResourceTagSet ResourceTagSet `xml:"ResourceTagSet"`
}

type ListTagsForResourcesRequest struct {
	ResourceType string   `xml:"-" httpLabel:"ResourceType"`
	ResourceIds  []string `xml:"ResourceIds>ResourceId"`
}

type ListTagsForResourcesResponse struct {
	ResourceTagSets []ResourceTagSet `xml:"ResourceTagSets>ResourceTagSet"`
}

type ListTrafficPoliciesRequest struct {
	TrafficPolicyIdMarker string `xml:"-" httpQuery:"trafficpolicyid"`
	MaxItems              int    `xml:"-" httpQuery:"maxitems"`
}

type ListTrafficPoliciesResponse struct {
	TrafficPolicySummaries []TrafficPolicySummary `xml:"TrafficPolicySummaries>TrafficPolicySummary"`
	IsTruncated            bool                   `xml:"IsTruncated"`
	TrafficPolicyIdMarker  string                 `xml:"TrafficPolicyIdMarker"`
	MaxItems               int                    `xml:"MaxItems"`
}

type ListTrafficPolicyInstancesByHostedZoneRequest struct {
	HostedZoneId                    string `xml:"-" httpQuery:"id"`
	TrafficPolicyInstanceNameMarker string `xml:"-" httpQuery:"trafficpolicyinstancename"`
	TrafficPolicyInstanceTypeMarker string `xml:"-" httpQuery:"trafficpolicyinstancetype"`
	MaxItems                        int    `xml:"-" httpQuery:"maxitems"`
}

type ListTrafficPolicyInstancesByHostedZoneResponse struct {
	TrafficPolicyInstances          []TrafficPolicyInstance `xml:"TrafficPolicyInstances>TrafficPolicyInstance"`
	TrafficPolicyInstanceNameMarker string                  `xml:"TrafficPolicyInstanceNameMarker,omitempty"`
	TrafficPolicyInstanceTypeMarker string                  `xml:"TrafficPolicyInstanceTypeMarker,omitempty"`
	IsTruncated                     bool                    `xml:"IsTruncated"`
	MaxItems                        int                     `xml:"MaxItems"`
}

type ListTrafficPolicyInstancesByPolicyRequest struct {
	TrafficPolicyId                 string `xml:"-" httpQuery:"id"`
	TrafficPolicyVersion            int    `xml:"-" httpQuery:"version"`
	HostedZoneIdMarker              string `xml:"-" httpQuery:"hostedzoneid"`
	TrafficPolicyInstanceNameMarker string `xml:"-" httpQuery:"trafficpolicyinstancename"`
	TrafficPolicyInstanceTypeMarker string `xml:"-" httpQuery:"trafficpolicyinstancetype"`
	MaxItems                        int    `xml:"-" httpQuery:"maxitems"`
}

type ListTrafficPolicyInstancesByPolicyResponse struct {
	TrafficPolicyInstances          []TrafficPolicyInstance `xml:"TrafficPolicyInstances>TrafficPolicyInstance"`
	HostedZoneIdMarker              string                  `xml:"HostedZoneIdMarker,omitempty"`
	TrafficPolicyInstanceNameMarker string                  `xml:"TrafficPolicyInstanceNameMarker,omitempty"`
	TrafficPolicyInstanceTypeMarker string                  `xml:"TrafficPolicyInstanceTypeMarker,omitempty"`
	IsTruncated                     bool                    `xml:"IsTruncated"`
	MaxItems                        int                     `xml:"MaxItems"`
}

type ListTrafficPolicyInstancesRequest struct {
	HostedZoneIdMarker              string `xml:"-" httpQuery:"hostedzoneid"`
	TrafficPolicyInstanceNameMarker string `xml:"-" httpQuery:"trafficpolicyinstancename"`
	TrafficPolicyInstanceTypeMarker string `xml:"-" httpQuery:"trafficpolicyinstancetype"`
	MaxItems                        int    `xml:"-" httpQuery:"maxitems"`
}

type ListTrafficPolicyInstancesResponse struct {
	TrafficPolicyInstances          []TrafficPolicyInstance `xml:"TrafficPolicyInstances>TrafficPolicyInstance"`
	HostedZoneIdMarker              string                  `xml:"HostedZoneIdMarker,omitempty"`
	TrafficPolicyInstanceNameMarker string                  `xml:"TrafficPolicyInstanceNameMarker,omitempty"`
	TrafficPolicyInstanceTypeMarker string                  `xml:"TrafficPolicyInstanceTypeMarker,omitempty"`
	IsTruncated                     bool                    `xml:"IsTruncated"`
	MaxItems                        int                     `xml:"MaxItems"`
}

type ListTrafficPolicyVersionsRequest struct {
	Id                         string `xml:"-" httpLabel:"Id"`
	TrafficPolicyVersionMarker string `xml:"-" httpQuery:"trafficpolicyversion"`
	MaxItems                   int    `xml:"-" httpQuery:"maxitems"`
}

type ListTrafficPolicyVersionsResponse struct {
	TrafficPolicies            []TrafficPolicy `xml:"TrafficPolicies>TrafficPolicy"`
	IsTruncated                bool            `xml:"IsTruncated"`
	TrafficPolicyVersionMarker string          `xml:"TrafficPolicyVersionMarker"`
	MaxItems                   int             `xml:"MaxItems"`
}

type QueryLoggingConfig struct {
	Id                        string `xml:"Id"`
	HostedZoneId              string `xml:"HostedZoneId"`
	CloudWatchLogsLogGroupArn string `xml:"CloudWatchLogsLogGroupArn"`
}

type ResourceRecord struct {
	Value string `xml:"Value"`
}

type ResourceRecordSet struct {
	RecordId                string                `xml:"-" json:",omitempty"` // Console list identity.
	Name                    string                `xml:"Name"`
	Type                    string                `xml:"Type"`
	SetIdentifier           string                `xml:"SetIdentifier,omitempty"`
	Weight                  *int64                `xml:"Weight,omitempty"`
	Region                  string                `xml:"Region,omitempty"`
	GeoLocation             *GeoLocation          `xml:"GeoLocation,omitempty"`
	Failover                string                `xml:"Failover,omitempty"`
	MultiValueAnswer        bool                  `xml:"MultiValueAnswer,omitempty"`
	TTL                     *int64                `xml:"TTL,omitempty"`
	ResourceRecords         []ResourceRecord      `xml:"ResourceRecords>ResourceRecord"`
	AliasTarget             *AliasTarget          `xml:"AliasTarget,omitempty"`
	HealthCheckId           string                `xml:"HealthCheckId,omitempty"`
	TrafficPolicyInstanceId string                `xml:"TrafficPolicyInstanceId,omitempty"`
	CidrRoutingConfig       *CidrRoutingConfig    `xml:"CidrRoutingConfig,omitempty"`
	GeoProximityLocation    *GeoProximityLocation `xml:"GeoProximityLocation,omitempty"`
}

type ResourceTagSet struct {
	ResourceType string `xml:"ResourceType,omitempty"`
	ResourceId   string `xml:"ResourceId,omitempty"`
	Tags         []Tag  `xml:"Tags>Tag"`
}

type StatusReport struct {
	Status      string    `xml:"Status,omitempty"`
	CheckedTime time.Time `xml:"CheckedTime,omitempty"`
}

type Tag struct {
	Key   string `xml:"Key,omitempty"`
	Value string `xml:"Value,omitempty"`
}

type TrafficPolicy struct {
	Id       string `xml:"Id"`
	Version  int    `xml:"Version"`
	Name     string `xml:"Name"`
	Type     string `xml:"Type"`
	Document string `xml:"Document"`
	Comment  string `xml:"Comment,omitempty"`
}

type TrafficPolicyInstance struct {
	Id                   string `xml:"Id"`
	HostedZoneId         string `xml:"HostedZoneId"`
	Name                 string `xml:"Name"`
	TTL                  int64  `xml:"TTL"`
	State                string `xml:"State"`
	Message              string `xml:"Message"`
	TrafficPolicyId      string `xml:"TrafficPolicyId"`
	TrafficPolicyVersion int    `xml:"TrafficPolicyVersion"`
	TrafficPolicyType    string `xml:"TrafficPolicyType"`
}

type TrafficPolicySummary struct {
	Id                 string `xml:"Id"`
	Name               string `xml:"Name"`
	Type               string `xml:"Type"`
	LatestVersion      int    `xml:"LatestVersion"`
	TrafficPolicyCount int    `xml:"TrafficPolicyCount"`
}

type UpdateHealthCheckRequest struct {
	HealthCheckId                string           `xml:"-" httpLabel:"HealthCheckId"`
	HealthCheckVersion           *int64           `xml:"HealthCheckVersion,omitempty"`
	IPAddress                    *string          `xml:"IPAddress,omitempty"`
	Port                         *int             `xml:"Port,omitempty"`
	ResourcePath                 *string          `xml:"ResourcePath,omitempty"`
	FullyQualifiedDomainName     *string          `xml:"FullyQualifiedDomainName,omitempty"`
	SearchString                 *string          `xml:"SearchString,omitempty"`
	FailureThreshold             *int             `xml:"FailureThreshold,omitempty"`
	Inverted                     *bool            `xml:"Inverted,omitempty"`
	Disabled                     *bool            `xml:"Disabled,omitempty"`
	HealthThreshold              *int             `xml:"HealthThreshold,omitempty"`
	ChildHealthChecks            []string         `xml:"ChildHealthChecks>ChildHealthCheck"`
	EnableSNI                    *bool            `xml:"EnableSNI,omitempty"`
	Regions                      []string         `xml:"Regions>Region"`
	AlarmIdentifier              *AlarmIdentifier `xml:"AlarmIdentifier,omitempty"`
	InsufficientDataHealthStatus string           `xml:"InsufficientDataHealthStatus,omitempty"`
	ResetElements                []string         `xml:"ResetElements>ResettableElementName"`
}

type UpdateHealthCheckResponse struct {
	HealthCheck HealthCheck `xml:"HealthCheck"`
}

type UpdateHostedZoneCommentRequest struct {
	Id      string `xml:"-" httpLabel:"Id"`
	Comment string `xml:"Comment,omitempty"`
}

type UpdateHostedZoneCommentResponse struct {
	HostedZone HostedZone `xml:"HostedZone"`
}

type UpdateTrafficPolicyCommentRequest struct {
	Id      string `xml:"-" httpLabel:"Id"`
	Version int    `xml:"-" httpLabel:"Version"`
	Comment string `xml:"Comment"`
}

type UpdateTrafficPolicyCommentResponse struct {
	TrafficPolicy TrafficPolicy `xml:"TrafficPolicy"`
}

type UpdateTrafficPolicyInstanceRequest struct {
	Id                   string `xml:"-" httpLabel:"Id"`
	TTL                  int64  `xml:"TTL"`
	TrafficPolicyId      string `xml:"TrafficPolicyId"`
	TrafficPolicyVersion int    `xml:"TrafficPolicyVersion"`
}

type UpdateTrafficPolicyInstanceResponse struct {
	TrafficPolicyInstance TrafficPolicyInstance `xml:"TrafficPolicyInstance"`
}

type VPC struct {
	VPCRegion string `xml:"VPCRegion,omitempty"`
	VPCId     string `xml:"VPCId,omitempty"`
}

func (s *Service) register() {
	bind(s, "CreateHostedZone", "POST /2013-04-01/hostedzone", 201, true, s.createHostedZone)
	bind(s, "GetHostedZone", "GET /2013-04-01/hostedzone/{Id}", 200, false, s.getHostedZone)
	bind(s, "ListHostedZones", "GET /2013-04-01/hostedzone", 200, false, s.listHostedZones)
	bind(s, "ListHostedZonesByName", "GET /2013-04-01/hostedzonesbyname", 200, false, s.listHostedZonesByName)
	bind(s, "GetHostedZoneCount", "GET /2013-04-01/hostedzonecount", 200, false, s.getHostedZoneCount)
	bind(s, "DeleteHostedZone", "DELETE /2013-04-01/hostedzone/{Id}", 200, true, s.deleteHostedZone)
	bind(s, "UpdateHostedZoneComment", "POST /2013-04-01/hostedzone/{Id}", 200, true, s.updateHostedZoneComment)
	bind(s, "AssociateVPCWithHostedZone", "POST /2013-04-01/hostedzone/{HostedZoneId}/associatevpc", 200, true, s.associateVPCWithHostedZone)
	bind(s, "DisassociateVPCFromHostedZone", "POST /2013-04-01/hostedzone/{HostedZoneId}/disassociatevpc", 200, true, s.disassociateVPCFromHostedZone)
	bind(s, "CreateReusableDelegationSet", "POST /2013-04-01/delegationset", 201, true, s.createReusableDelegationSet)
	bind(s, "GetReusableDelegationSet", "GET /2013-04-01/delegationset/{Id}", 200, false, s.getReusableDelegationSet)
	bind(s, "ListReusableDelegationSets", "GET /2013-04-01/delegationset", 200, false, s.listReusableDelegationSets)
	bind(s, "DeleteReusableDelegationSet", "DELETE /2013-04-01/delegationset/{Id}", 200, true, s.deleteReusableDelegationSet)
	bind(s, "ChangeResourceRecordSets", "POST /2013-04-01/hostedzone/{HostedZoneId}/rrset", 200, true, s.changeResourceRecordSets)
	bind(s, "ListResourceRecordSets", "GET /2013-04-01/hostedzone/{HostedZoneId}/rrset", 200, false, s.listResourceRecordSets)
	bind(s, "GetChange", "GET /2013-04-01/change/{Id}", 200, false, s.getChange)
	bind(s, "ChangeTagsForResource", "POST /2013-04-01/tags/{ResourceType}/{ResourceId}", 200, true, s.changeTagsForResource)
	bind(s, "ListTagsForResource", "GET /2013-04-01/tags/{ResourceType}/{ResourceId}", 200, false, s.listTagsForResource)
	bind(s, "ListTagsForResources", "POST /2013-04-01/tags/{ResourceType}", 200, false, s.listTagsForResources)
	bind(s, "CreateHealthCheck", "POST /2013-04-01/healthcheck", 201, true, s.createHealthCheck)
	bind(s, "GetHealthCheck", "GET /2013-04-01/healthcheck/{HealthCheckId}", 200, false, s.getHealthCheck)
	bind(s, "ListHealthChecks", "GET /2013-04-01/healthcheck", 200, false, s.listHealthChecks)
	bind(s, "GetHealthCheckCount", "GET /2013-04-01/healthcheckcount", 200, false, s.getHealthCheckCount)
	bind(s, "UpdateHealthCheck", "POST /2013-04-01/healthcheck/{HealthCheckId}", 200, true, s.updateHealthCheck)
	bind(s, "DeleteHealthCheck", "DELETE /2013-04-01/healthcheck/{HealthCheckId}", 200, true, s.deleteHealthCheck)
	bind(s, "GetHealthCheckStatus", "GET /2013-04-01/healthcheck/{HealthCheckId}/status", 200, false, s.getHealthCheckStatus)
	bind(s, "GetHealthCheckLastFailureReason", "GET /2013-04-01/healthcheck/{HealthCheckId}/lastfailurereason", 200, false, s.getHealthCheckLastFailureReason)
	bind(s, "CreateQueryLoggingConfig", "POST /2013-04-01/queryloggingconfig", 201, true, s.createQueryLoggingConfig)
	bind(s, "GetQueryLoggingConfig", "GET /2013-04-01/queryloggingconfig/{Id}", 200, false, s.getQueryLoggingConfig)
	bind(s, "ListQueryLoggingConfigs", "GET /2013-04-01/queryloggingconfig", 200, false, s.listQueryLoggingConfigs)
	bind(s, "DeleteQueryLoggingConfig", "DELETE /2013-04-01/queryloggingconfig/{Id}", 200, true, s.deleteQueryLoggingConfig)
	bind(s, "EnableHostedZoneDNSSEC", "POST /2013-04-01/hostedzone/{HostedZoneId}/enable-dnssec", 200, true, s.enableHostedZoneDNSSEC)
	bind(s, "DisableHostedZoneDNSSEC", "POST /2013-04-01/hostedzone/{HostedZoneId}/disable-dnssec", 200, true, s.disableHostedZoneDNSSEC)
	bind(s, "GetDNSSEC", "GET /2013-04-01/hostedzone/{HostedZoneId}/dnssec", 200, false, s.getDNSSEC)
	bind(s, "CreateKeySigningKey", "POST /2013-04-01/keysigningkey", 201, true, s.createKeySigningKey)
	bind(s, "ActivateKeySigningKey", "POST /2013-04-01/keysigningkey/{HostedZoneId}/{Name}/activate", 200, true, s.activateKeySigningKey)
	bind(s, "DeactivateKeySigningKey", "POST /2013-04-01/keysigningkey/{HostedZoneId}/{Name}/deactivate", 200, true, s.deactivateKeySigningKey)
	bind(s, "DeleteKeySigningKey", "DELETE /2013-04-01/keysigningkey/{HostedZoneId}/{Name}", 200, true, s.deleteKeySigningKey)
	bind(s, "CreateTrafficPolicy", "POST /2013-04-01/trafficpolicy", 201, true, s.createTrafficPolicy)
	bind(s, "CreateTrafficPolicyVersion", "POST /2013-04-01/trafficpolicy/{Id}", 201, true, s.createTrafficPolicyVersion)
	bind(s, "GetTrafficPolicy", "GET /2013-04-01/trafficpolicy/{Id}/{Version}", 200, false, s.getTrafficPolicy)
	bind(s, "ListTrafficPolicies", "GET /2013-04-01/trafficpolicies", 200, false, s.listTrafficPolicies)
	bind(s, "ListTrafficPolicyVersions", "GET /2013-04-01/trafficpolicies/{Id}/versions", 200, false, s.listTrafficPolicyVersions)
	bind(s, "UpdateTrafficPolicyComment", "POST /2013-04-01/trafficpolicy/{Id}/{Version}", 200, true, s.updateTrafficPolicyComment)
	bind(s, "DeleteTrafficPolicy", "DELETE /2013-04-01/trafficpolicy/{Id}/{Version}", 200, true, s.deleteTrafficPolicy)
	bind(s, "CreateTrafficPolicyInstance", "POST /2013-04-01/trafficpolicyinstance", 201, true, s.createTrafficPolicyInstance)
	bind(s, "GetTrafficPolicyInstance", "GET /2013-04-01/trafficpolicyinstance/{Id}", 200, false, s.getTrafficPolicyInstance)
	bind(s, "ListTrafficPolicyInstances", "GET /2013-04-01/trafficpolicyinstances", 200, false, s.listTrafficPolicyInstances)
	bind(s, "ListTrafficPolicyInstancesByHostedZone", "GET /2013-04-01/trafficpolicyinstances/hostedzone", 200, false, s.listTrafficPolicyInstancesByHostedZone)
	bind(s, "ListTrafficPolicyInstancesByPolicy", "GET /2013-04-01/trafficpolicyinstances/trafficpolicy", 200, false, s.listTrafficPolicyInstancesByPolicy)
	bind(s, "GetTrafficPolicyInstanceCount", "GET /2013-04-01/trafficpolicyinstancecount", 200, false, s.getTrafficPolicyInstanceCount)
	bind(s, "UpdateTrafficPolicyInstance", "POST /2013-04-01/trafficpolicyinstance/{Id}", 200, true, s.updateTrafficPolicyInstance)
	bind(s, "DeleteTrafficPolicyInstance", "DELETE /2013-04-01/trafficpolicyinstance/{Id}", 200, true, s.deleteTrafficPolicyInstance)
}
